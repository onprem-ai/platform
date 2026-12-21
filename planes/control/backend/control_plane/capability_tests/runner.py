"""Running the capability test cases against one deployed model.

``run_capability_tests`` runs the cases of the wanted suites through one
``OpenAiEndpoint`` and answers one result per case and streaming mode, in the set's
order. A few cases run at a time: a deployed model serves clients while it is tested,
and the cases are independent of each other. A case that cannot get an answer is a
failed case with the complete reason, never an exception of the run.
"""

from __future__ import annotations

import asyncio
import functools
import time
from collections.abc import Sequence

from pydantic import BaseModel, ConfigDict

from control_plane.ai_deploy_profiles import AiDeployCapabilities
from control_plane.capability_tests.cases import (
    CAPABILITY_TEST_CASES,
    CapabilityTestCase,
    CapabilityTestOutcome,
    CapabilityTestSuite,
    Verdict,
)
from control_plane.capability_tests.endpoint import EndpointRequestFailed, OpenAiEndpoint, cropped

#: How many cases run at a time against the model.
CASES_AT_A_TIME = 4

#: The longest detail of one result.
MAXIMUM_DETAIL_CHARACTERS = 1000


class CapabilityTestResult(BaseModel):
    """What one case found in one streaming mode."""

    model_config = ConfigDict(extra="forbid", strict=True)

    suite: CapabilityTestSuite
    case: str
    #: Whether the case's chat requests were streamed. An embeddings case is never
    #: streamed.
    streaming: bool
    outcome: CapabilityTestOutcome
    detail: str
    duration_ms: int


def suites_of_capabilities(capabilities: AiDeployCapabilities) -> list[CapabilityTestSuite]:
    """The suites that test what a deploy profile declares, in the set's order.

    A model that answers in text gets the chat and the output integrity suites, the
    tools suite when it declares tool use, the vision suite when it takes images,
    and the vision-with-tools suite when it declares both. A model that declares
    embeddings gets the embeddings suite.
    """
    answers_in_text = "text" in capabilities.output
    takes_images = "image" in capabilities.input
    suites: list[CapabilityTestSuite] = []
    if answers_in_text:
        suites.append("chat")
        if capabilities.tool_use:
            suites.append("tools")
        if takes_images:
            suites.append("vision")
        if takes_images and capabilities.tool_use:
            suites.append("vision-tools")
        suites.append("integrity")
    if capabilities.embedding:
        suites.append("embeddings")
    return suites


async def _verdict_of(
    case: CapabilityTestCase, endpoint: OpenAiEndpoint, streaming: bool
) -> Verdict:
    try:
        if case.chat is not None:
            return await case.chat(functools.partial(endpoint.chat, streaming=streaming))
        assert case.embed is not None  # a case holds exactly one of the two
        return await case.embed(endpoint.embeddings)
    except EndpointRequestFailed as failed:
        return Verdict(outcome="failed", detail=str(failed))


async def run_capability_tests(
    endpoint: OpenAiEndpoint, suites: Sequence[str]
) -> list[CapabilityTestResult]:
    """Run every case of ``suites`` and answer one result per case and streaming
    mode, in the set's order."""
    wanted = [
        (case, streaming)
        for case in CAPABILITY_TEST_CASES
        if case.suite in suites
        for streaming in case.streaming_modes
    ]
    at_a_time = asyncio.Semaphore(CASES_AT_A_TIME)

    async def run_one(case: CapabilityTestCase, streaming: bool) -> CapabilityTestResult:
        async with at_a_time:
            started = time.monotonic()
            verdict = await _verdict_of(case, endpoint, streaming)
            return CapabilityTestResult(
                suite=case.suite,
                case=case.name,
                streaming=streaming,
                outcome=verdict.outcome,
                detail=cropped(verdict.detail, MAXIMUM_DETAIL_CHARACTERS),
                duration_ms=int((time.monotonic() - started) * 1000),
            )

    # gather() without return_exceptions: a case answers its failure as a result, so
    # an exception here is a defect of a case, and it ends the run with its trace.
    return list(await asyncio.gather(*(run_one(case, streaming) for case, streaming in wanted)))
