"""Capability tests: a fixed set of requests that check what a model's API does, the
way a client meets it: a deployed inference service or one of its replicas through
the API gateway, or an OpenAI-compatible endpoint outside this deployment.

The smoke test asks whether a model answers at all, and a replica benchmark how fast.
The capability tests ask whether the serving stack does what clients rely on: tool
calls as structured ``tool_calls`` under every ``tool_choice``, streamed tool calls
numbered in arrival order, pictures seen, answers free of parser markup, embeddings.
``cases.py`` holds the set, ``runner.py`` runs it, ``api.py`` is the command an
operator or an agent calls.
"""

from control_plane.capability_tests.api import router
from control_plane.capability_tests.cases import (
    CAPABILITY_TEST_CASES,
    CAPABILITY_TEST_SUITES,
    CapabilityTestCase,
    CapabilityTestSuite,
)
from control_plane.capability_tests.endpoint import ChatAnswer, EndpointRequestFailed, OpenAiEndpoint
from control_plane.capability_tests.runner import (
    CapabilityTestResult,
    run_capability_tests,
    suites_of_capabilities,
)

__all__ = [
    "CAPABILITY_TEST_CASES",
    "CAPABILITY_TEST_SUITES",
    "CapabilityTestCase",
    "CapabilityTestResult",
    "CapabilityTestSuite",
    "ChatAnswer",
    "EndpointRequestFailed",
    "OpenAiEndpoint",
    "router",
    "run_capability_tests",
    "suites_of_capabilities",
]
