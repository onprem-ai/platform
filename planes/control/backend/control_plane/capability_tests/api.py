"""The capability tests over HTTP and MCP: run the set against one target.

``POST /api/v1/inference-services/capability-tests/run`` runs the suites against one
of three targets and answers one result per case:

- an inference service, through the API gateway by its model name, the way a client
  reaches it;
- one replica, through the API gateway's path to exactly that replica, to tell one
  replica that answers differently from the others;
- an OpenAI-compatible endpoint outside this deployment, to test another API with the
  same set or to compare a deployed model with it.

Nothing is stored: the answer is the record, and a caller that wants to keep it
writes it where it keeps its findings (a deploy profile's journal). Being a JSON
command route, it is also the MCP operation an agent calls after a deploy and after
every change that can change answers (``mcp_endpoint``: every such route is one).
"""

from __future__ import annotations

from typing import Annotated, Any, Self
from urllib.parse import urlsplit

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field, SecretStr, model_validator
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import Permission, User, require_permission
from control_plane.capability_tests.cases import CAPABILITY_TEST_SUITES, CapabilityTestSuite
from control_plane.capability_tests.endpoint import EndpointRequestFailed, OpenAiEndpoint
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
from control_plane.models import DesiredInferenceServiceReplicaRow, DesiredInferenceServiceRow
from control_plane.outbound_http import external_http_client, internal_service_http_client
from control_plane.smoke_tests import service_ids_with_a_reachable_replica

router = APIRouter(
    prefix="/api/v1/inference-services/capability-tests", tags=["inference services"]
)

#: The service whose API gateway key the capability tests send their requests with
#: (``service_api_keys.SERVICE_API_KEYS``), so their traffic has its own key name.
CAPABILITY_TEST_SERVICE = "capability-test"

#: One request's timeout: a reasoning model may think for a while before a tool call.
CAPABILITY_TEST_REQUEST_TIMEOUT_SECONDS = 180.0

_TARGET_FIELDS = ("inference_service_id", "inference_service_replica_id", "endpoint_base_url")


class RunCapabilityTestsRequest(BaseModel):
    """What to test (exactly one of an inference service, a replica and an endpoint
    outside this deployment), and with which suites."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_id: str | None = Field(
        default=None,
        min_length=1,
        max_length=64,
        description=(
            "Test this inference service through the API gateway by its model name, "
            "the way a client reaches it: an inference_service_id from "
            "POST /api/v1/inference-services/list. It needs a replica that serves; "
            "with several replicas the gateway chooses one per request."
        ),
    )
    inference_service_replica_id: str | None = Field(
        default=None,
        min_length=1,
        max_length=64,
        description=(
            "Test exactly this replica, through the API gateway's path to one replica: "
            "an inference_service_replica_id from POST /api/v1/inference-services/list. "
            "Use it when one replica answers differently from the others."
        ),
    )
    endpoint_base_url: str | None = Field(
        default=None,
        min_length=1,
        max_length=2048,
        description=(
            "Test an OpenAI-compatible endpoint outside this deployment: its base "
            "address, which ends in /v1 (https://llm.example.com/v1). The control "
            "plane sends the requests itself, so it must be able to reach the address. "
            "Needs endpoint_model and suites."
        ),
    )
    endpoint_model: str | None = Field(
        default=None,
        min_length=1,
        max_length=255,
        description="The model name to send to endpoint_base_url. Only with endpoint_base_url.",
    )
    # SecretStr so the request's repr -- a log line, a stack trace's locals -- is masked.
    endpoint_api_key: SecretStr | None = Field(
        default=None,
        description=(
            "The API key endpoint_base_url asks for, sent as a bearer token; omit it "
            "for an endpoint without authentication. Only with endpoint_base_url. It "
            "is used for this run only: never stored, and never part of a result."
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
            "from a picture), integrity (no parser markup in the text, answers that "
            "end, no repetition, reasoning effort levels), embeddings. For an inference "
            "service or a replica, omit it to run the suites that fit what its deploy "
            "profile declares under model.capabilities; a suite named here runs "
            "whatever the profile declares, and its cases fail on a model that cannot "
            "do them. Required with endpoint_base_url. Name one suite to keep a run "
            "short."
        ),
    )
    extra_request_fields: dict[str, Any] | None = Field(
        default=None,
        description=(
            "Fields added to every chat completion request of the run, for a setting "
            "the model reads from the request. One call tests one reasoning mode: call "
            "once per mode, each with that mode's fields, for example "
            '{"chat_template_kwargs": {"thinking": false}} for a model whose chat '
            "template takes that switch. A field a case sets itself (messages, tools, "
            "tool_choice) is not replaced."
        ),
    )

    @model_validator(mode="after")
    def _names_one_whole_target(self) -> Self:
        named = [field for field in _TARGET_FIELDS if getattr(self, field) is not None]
        if len(named) != 1:
            raise ValueError(
                "name exactly one of inference_service_id, inference_service_replica_id "
                f"and endpoint_base_url; this request names {named or 'none of them'}"
            )
        if self.endpoint_base_url is None:
            for field in ("endpoint_model", "endpoint_api_key"):
                if getattr(self, field) is not None:
                    raise ValueError(f"{field} is only for a run with endpoint_base_url")
            return self
        address = urlsplit(self.endpoint_base_url)
        if address.scheme not in ("http", "https") or not address.netloc:
            raise ValueError(
                "endpoint_base_url must be an http or https address such as "
                "https://llm.example.com/v1"
            )
        if self.endpoint_model is None:
            raise ValueError("a run with endpoint_base_url needs endpoint_model")
        if self.suites is None:
            raise ValueError(
                "a run with endpoint_base_url needs suites: an endpoint outside this "
                "deployment has no deploy profile to take them from"
            )
        return self


class CapabilityTestReport(BaseModel):
    """What a run found: one result per case and streaming mode."""

    model_config = ConfigDict(extra="forbid", strict=True)

    #: The target, as the request named it: exactly one of the three is set.
    inference_service_id: str | None
    inference_service_replica_id: str | None
    endpoint_base_url: str | None
    #: The model name the requests carried.
    model: str
    #: The suites that ran, in the order of the results.
    suites: list[CapabilityTestSuite]
    passed: int
    failed: int
    not_applicable: int
    results: list[CapabilityTestResult]


class _DeployedService(BaseModel):
    """What a run needs of a deployed inference service."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_id: str
    #: None for a service clients reach only by its id.
    routing_model_id: str | None
    declared_suites: list[CapabilityTestSuite]
    #: Where the service's OpenAI API listens inside a replica; None when the deploy
    #: recorded none.
    openai_upstream_container: str | None
    openai_upstream_port: int | None


async def _deployed_service(
    request: Request, database_session: AsyncSession, inference_service_id: str
) -> _DeployedService:
    row = await database_session.get(DesiredInferenceServiceRow, inference_service_id)
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No inference service {inference_service_id!r}; "
                "POST /api/v1/inference-services/list lists every deployed one."
            ),
        )
    name = row.routing_model_id or inference_service_id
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
                f"The capability tests of model {name} could not read the files it was "
                f"deployed with: {unreadable}"
            ),
        ) from unreadable
    if loaded.document.api.openai is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Model {name} declares no OpenAI-compatible API (api.openai in its "
                "ai-deploy.yaml), and the capability tests send OpenAI chat completion "
                "and embeddings requests. A model reached only through another API has "
                "no capability tests yet."
            ),
        )
    return _DeployedService(
        inference_service_id=inference_service_id,
        routing_model_id=row.routing_model_id,
        declared_suites=suites_of_capabilities(loaded.document.model.capabilities),
        openai_upstream_container=row.openai_upstream_container,
        openai_upstream_port=row.openai_upstream_port,
    )


async def _service_target(
    request: Request, database_session: AsyncSession, inference_service_id: str
) -> _DeployedService:
    service = await _deployed_service(request, database_session, inference_service_id)
    if service.routing_model_id is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference service {inference_service_id!r} has no model name clients "
                "reach it by. Test one of its replicas instead: name its "
                "inference_service_replica_id."
            ),
        )
    reachable = await service_ids_with_a_reachable_replica(database_session, [inference_service_id])
    if inference_service_id not in reachable:
        raise ExpectedWaitRefusal(
            f"No replica of model {service.routing_model_id} serves yet, so its capability "
            "tests cannot run. Wait until a replica is ready (Models shows its state), "
            "then run them again."
        )
    return service


async def _replica_target(
    request: Request, database_session: AsyncSession, inference_service_replica_id: str
) -> _DeployedService:
    replica = await database_session.get(
        DesiredInferenceServiceReplicaRow, inference_service_replica_id
    )
    if replica is None or replica.removal_requested_at is not None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No replica {inference_service_replica_id!r}; "
                "POST /api/v1/inference-services/list lists every service's replicas."
            ),
        )
    service = await _deployed_service(request, database_session, replica.inference_service_id)
    if service.openai_upstream_container is None or service.openai_upstream_port is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The deploy of replica {inference_service_replica_id!r} recorded no "
                "container and port for its OpenAI-compatible API, so there is no path "
                "to this one replica. Test its inference service instead: name its "
                "inference_service_id."
            ),
        )
    return service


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
    """Run the capability tests of a model: fixed requests, pass or fail per case.

    The target is exactly one of three. An inference service is tested through the
    API gateway by its model name, the way a client reaches it; with several replicas
    the gateway chooses one per request. One replica is tested through the gateway's
    path to exactly that replica. An OpenAI-compatible endpoint outside this
    deployment is tested at its base address, with the key it asks for, if any: the
    same set against another API.

    The model answers the requests next to its clients' requests, four cases at a
    time, so clients may wait a little longer while a run lasts. They check the
    serving stack, not how clever the model is: a tool call arrives as structured
    tool_calls under every tool_choice (auto, required, a named tool, none), streamed
    tool calls are numbered in the order they arrive, a tool result is used, a tool
    loop ends in an answer, a picture is seen, the text holds no leaked template or
    parser tokens and stops by itself instead of at the token limit, embeddings come
    back. Every case that sends chat completions runs twice, streamed and not
    streamed.

    Each result has an outcome and a detail that quotes what the model answered:
    passed, failed, or not-applicable when the model lacks what the case compares
    (a model without reasoning effort levels). Answers vary between runs: run a case
    that failed once again before acting on it. The control plane stores no result
    and changes no setting: the answer is the whole record. Requests to a deployed
    model count in the usage figures like any client's, under the API gateway key
    service-capability-test. A run of every suite takes from under a minute to
    several minutes with a reasoning model; name one suite to keep a call short.

    Refusals: 404 for an inference service or a replica that does not exist; 409
    while no replica of a service serves (wait, then run again), when the files it
    was deployed with cannot be read (the answer says why), for a model whose deploy
    profile declares no OpenAI-compatible API, and when a replica does not answer
    which model it serves (the answer holds the reason).
    """
    if run_request.endpoint_base_url is not None:
        # The validator made sure of both.
        assert run_request.endpoint_model is not None and run_request.suites is not None
        suites = _in_set_order(run_request.suites)
        api_key = (
            run_request.endpoint_api_key.get_secret_value()
            if run_request.endpoint_api_key is not None
            else None
        )
        async with await external_http_client(
            timeout=CAPABILITY_TEST_REQUEST_TIMEOUT_SECONDS
        ) as client:
            results = await run_capability_tests(
                OpenAiEndpoint(
                    client=client,
                    openai_base_url=run_request.endpoint_base_url,
                    api_key=api_key,
                    model=run_request.endpoint_model,
                    extra_request_fields=run_request.extra_request_fields or {},
                ),
                suites,
            )
        return _report(run_request, run_request.endpoint_model, suites, results)

    if run_request.inference_service_replica_id is not None:
        service = await _replica_target(
            request, database_session, run_request.inference_service_replica_id
        )
        openai_base_url = (
            f"{settings.api_gateway_http_url.rstrip('/')}/_debug/replicas/"
            f"{run_request.inference_service_replica_id}/"
            f"{service.openai_upstream_container}/{service.openai_upstream_port}/v1"
        )
    else:
        assert run_request.inference_service_id is not None  # the validator's third case
        service = await _service_target(request, database_session, run_request.inference_service_id)
        openai_base_url = f"{settings.api_gateway_http_url.rstrip('/')}/v1"
    # The run takes minutes and reads nothing more: the connection goes back now.
    await database_session.close()
    suites = _in_set_order(run_request.suites or service.declared_suites)
    api_key = _api_gateway_key(request)
    async with await internal_service_http_client(
        timeout=CAPABILITY_TEST_REQUEST_TIMEOUT_SECONDS
    ) as client:
        model = service.routing_model_id
        if run_request.inference_service_replica_id is not None:
            # The path to one replica passes the request to the engine as it is, so
            # it carries the name the engine serves, which the engine lists itself.
            try:
                model = await OpenAiEndpoint.first_served_model(client, openai_base_url, api_key)
            except EndpointRequestFailed as unanswered:
                raise ExpectedWaitRefusal(
                    f"Replica {run_request.inference_service_replica_id} did not answer "
                    f"which model it serves, so its capability tests cannot run: {unanswered}. "
                    "Wait until the replica is ready (Models shows its state), then run "
                    "them again."
                ) from unanswered
        assert model is not None  # a service target without a model name was refused
        results = await run_capability_tests(
            OpenAiEndpoint(
                client=client,
                openai_base_url=openai_base_url,
                api_key=api_key,
                model=model,
                extra_request_fields=run_request.extra_request_fields or {},
            ),
            suites,
        )
    return _report(run_request, model, suites, results)


def _in_set_order(suites: list[CapabilityTestSuite]) -> list[CapabilityTestSuite]:
    return [suite for suite in CAPABILITY_TEST_SUITES if suite in suites]


def _report(
    run_request: RunCapabilityTestsRequest,
    model: str,
    suites: list[CapabilityTestSuite],
    results: list[CapabilityTestResult],
) -> CapabilityTestReport:
    return CapabilityTestReport(
        inference_service_id=run_request.inference_service_id,
        inference_service_replica_id=run_request.inference_service_replica_id,
        endpoint_base_url=run_request.endpoint_base_url,
        model=model,
        suites=suites,
        passed=sum(result.outcome == "passed" for result in results),
        failed=sum(result.outcome == "failed" for result in results),
        not_applicable=sum(result.outcome == "not-applicable" for result in results),
        results=results,
    )


__all__ = ["router"]
