"""The API gateway raises its own open file limit: with the 1024 Docker commonly starts a
process with, about 500 requests at a time end in HTTP 502."""

import resource
from collections.abc import Iterator

import pytest

from api_gateway import __main__ as gateway_process


@pytest.fixture
def low_soft_limit() -> Iterator[int]:
    """This process with a soft limit of 1024, as Docker starts one; answers the hard limit."""
    soft_limit, hard_limit = resource.getrlimit(resource.RLIMIT_NOFILE)
    resource.setrlimit(resource.RLIMIT_NOFILE, (1024, hard_limit))
    try:
        yield hard_limit
    finally:
        resource.setrlimit(resource.RLIMIT_NOFILE, (soft_limit, hard_limit))


def test_the_limit_is_raised_before_the_server_starts(
    low_soft_limit: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    limits_at_start: list[tuple[int, int]] = []
    monkeypatch.setattr("sys.argv", ["api_gateway"])
    monkeypatch.setattr(
        gateway_process.uvicorn,
        "run",
        lambda *_args, **_kwargs: limits_at_start.append(
            resource.getrlimit(resource.RLIMIT_NOFILE)
        ),
    )

    gateway_process.main()

    assert limits_at_start == [(low_soft_limit, low_soft_limit)]
