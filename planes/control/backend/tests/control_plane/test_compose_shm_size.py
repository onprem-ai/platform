"""A compose service's ``shm_size`` is a size the inference node applies as written.

The node sets the container's ``/dev/shm`` to the plan's ``shm_size`` (platform issue 277),
so a size it cannot read, or zero, is a defect of the profile named when the profile is
parsed, not a refusal by the node while a deploy is already underway. Docker writes the
units with and without the trailing ``b`` (``32g``, ``32gb``): the catalog's profiles use
both forms, so both are read.
"""

import pytest

from control_plane.ai_deploy_compose import (
    AiDeployComposeError,
    compose_memory_bytes,
    parse_compose_profile,
)

COMPOSE = """services:
  inference:
    image: ___probe___/engine@sha256:0000000000000000000000000000000000000000000000000000000000000000
    shm_size: {shm_size}
"""


def _parse(shm_size: str) -> None:
    parse_compose_profile(COMPOSE.format(shm_size=shm_size).encode(), "compose.yaml of ___probe___")


@pytest.mark.parametrize(
    ("value", "bytes_"),
    [
        ("8G", 8 << 30),
        ("32gb", 32 << 30),
        ("16GB", 16 << 30),
        ("512mb", 512 << 20),
        ("1.5gb", 3 << 29),
        ("4kb", 4096),
        ("2tb", 2 << 40),
        ("1b", 1),
        ("100", 100),
        (1024, 1024),
    ],
)
def test_the_compose_units_are_read_with_and_without_the_trailing_b(
    value: str | int, bytes_: int
) -> None:
    assert compose_memory_bytes(value, "the shm_size value") == bytes_


@pytest.mark.parametrize("shm_size", ["8g", "32gb", "16GB", "512mb", "34359738368"])
def test_a_profile_with_a_readable_shm_size_is_accepted(shm_size: str) -> None:
    _parse(shm_size)


@pytest.mark.parametrize("shm_size", ["lots", "gb", "12 gb", "5gbb", "-1g"])
def test_a_profile_with_an_unreadable_shm_size_is_refused_naming_it(shm_size: str) -> None:
    with pytest.raises(AiDeployComposeError) as refused:
        _parse(shm_size)
    assert "shm_size" in str(refused.value)


def test_a_profile_with_a_zero_shm_size_is_refused_naming_it() -> None:
    with pytest.raises(AiDeployComposeError) as refused:
        _parse("0")
    assert "shm_size" in str(refused.value)
    assert "more than 0" in str(refused.value)


LIMITED_COMPOSE = """services:
  inference:
    image: ___probe___/engine@sha256:0000000000000000000000000000000000000000000000000000000000000000
    shm_size: {shm_size}
    deploy:
      resources:
        limits:
          memory: {memory}
"""


def _parse_limited(shm_size: str, memory: str) -> None:
    parse_compose_profile(
        LIMITED_COMPOSE.format(shm_size=shm_size, memory=memory).encode(),
        "compose.yaml of ___probe___",
    )


@pytest.mark.parametrize(("shm_size", "memory"), [("8g", "64g"), ("16gb", "16.5g"), ("512mb", "1g")])
def test_a_shm_size_below_the_memory_limit_is_accepted(shm_size: str, memory: str) -> None:
    _parse_limited(shm_size, memory)


@pytest.mark.parametrize(("shm_size", "memory"), [("16g", "16g"), ("16gb", "16g"), ("32g", "16g")])
def test_a_shm_size_at_or_above_the_memory_limit_is_refused_with_the_reason(
    shm_size: str, memory: str
) -> None:
    """/dev/shm counts against the container's memory limit: at or above it, the
    container is killed for lack of memory once its shared memory fills."""
    with pytest.raises(AiDeployComposeError) as refused:
        _parse_limited(shm_size, memory)
    message = str(refused.value)
    assert f"the shm_size value {shm_size!r} is not smaller than" in message
    assert f"deploy.resources.limits.memory value {memory!r}" in message
    assert "counts against its memory limit" in message


def test_a_shm_size_without_a_memory_limit_is_not_compared_with_any_machine() -> None:
    """Only the profile's own values are compared: whether a replica's memory fits a
    machine is the host RAM booking's question, not the profile check's."""
    _parse("2tb")


def test_a_deployment_plan_is_not_checked_against_its_memory_limit() -> None:
    """The rule is a profile check, not a rule of the subset both validators share
    (contracts/deployment-plans/compose-subset-conformance.yaml): a plan is rendered
    from a profile that passed it, so the plan's validation does not repeat it."""
    from control_plane.ai_deploy_compose import parse_deployment_plan_compose

    parse_deployment_plan_compose(
        LIMITED_COMPOSE.format(shm_size="32g", memory="16g").encode(), "compose.yaml of ___probe___"
    )
