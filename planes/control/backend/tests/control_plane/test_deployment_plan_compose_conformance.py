"""The shared compose subset conformance corpus, through the control plane's validator.

``contracts/deployment-plans/compose-subset-conformance.yaml`` is the one statement of
what a deployment plan's compose file may say. The inference node runs the same cases
through its own validator; a case accepted or refused here and not there (or the other
way round) is a subset the two sides disagree on, and a plan the control plane stores
that the node refuses to run.
"""

from pathlib import Path
from typing import Any

import pytest
import yaml

from control_plane.deployment_plans import (
    DEPLOYMENT_PLAN_FORMAT_VERSION,
    DeploymentPlanError,
    validate_deployment_plan_compose,
)

CORPUS_PATH = (
    Path(__file__).resolve().parents[5]
    / "contracts"
    / "deployment-plans"
    / "compose-subset-conformance.yaml"
)
CORPUS: dict[str, Any] = yaml.safe_load(CORPUS_PATH.read_bytes())
WHERE = "Conformance plan"


def _compose_of(case: dict[str, Any]) -> bytes:
    """The case's compose file: its own, or the base with its edits applied in order."""
    if "compose" in case:
        return case["compose"].encode()
    text: str = CORPUS["base_compose"]
    for edit in case["replace"]:
        assert edit["old"] in text, f"{case['name']}: the base has no {edit['old']!r}"
        text = text.replace(edit["old"], edit["new"], 1)
    return text.encode()


def _validate(case: dict[str, Any]) -> None:
    replica = CORPUS["replica"]
    validate_deployment_plan_compose(
        _compose_of(case),
        tuple(replica["gpu_uuids"]),
        tuple(replica["model_weight_directories"]),
        tuple(replica.get("env_file_names_as_rendered", [])),
        WHERE,
    )


def test_the_corpus_is_for_the_plan_format_this_control_plane_renders() -> None:
    assert CORPUS["deployment_plan_format_version"] == DEPLOYMENT_PLAN_FORMAT_VERSION


@pytest.mark.parametrize("case", CORPUS["accepted"], ids=lambda case: case["name"])
def test_an_accepted_case_passes(case: dict[str, Any]) -> None:
    _validate(case)


@pytest.mark.parametrize("case", CORPUS["refused"], ids=lambda case: case["name"])
def test_a_refused_case_is_refused_naming_its_cause(case: dict[str, Any]) -> None:
    with pytest.raises(DeploymentPlanError) as refusal:
        _validate(case)
    for name in case["names"]:
        assert name in str(refusal.value), f"{name!r} not in: {refusal.value}"
