"""The release vocabulary, once, at the boundary where a version enters."""

import pytest
from pydantic import ValidationError

from control_plane.software_updates.release_version import ReleaseVersion


def test_both_shapes_parse_with_their_bases() -> None:
    stable = ReleaseVersion(exact="3.1.0")
    assert stable.exact == "3.1.0"
    assert stable.stable_base == "3.1.0"
    assert not stable.is_candidate
    assert stable.base_tuple == (3, 1, 0)

    candidate = ReleaseVersion(exact="3.1.0-rc.3")
    assert candidate.exact == "3.1.0-rc.3"
    assert candidate.stable_base == "3.1.0"
    assert candidate.is_candidate
    # The candidate number never takes part in ordering.
    assert candidate.base_tuple == (3, 1, 0)


def test_a_string_parses_through_the_same_vocabulary() -> None:
    assert ReleaseVersion.model_validate("3.2.1-rc.4").exact == "3.2.1-rc.4"


def test_every_malformed_spelling_is_refused_with_the_vocabulary() -> None:
    for malformed in [
        "v3.1.0",
        "3.1",
        "3.1.0.0",
        "3.1.0-rc",
        "3.1.0-rc.x",
        "3.1.0-beta.1",
        "latest",
        "3.1.x",
        "",
        "3.1.0-dirty",
    ]:
        with pytest.raises(ValidationError, match="X.Y.Z"):
            ReleaseVersion.model_validate(malformed)


def test_two_parses_of_one_spelling_are_equal_and_frozen() -> None:
    first = ReleaseVersion(exact="3.1.0-rc.2")
    second = ReleaseVersion.model_validate("3.1.0-rc.2")
    assert first == second
    with pytest.raises(Exception, match="frozen|immutable"):
        first.exact = "3.2.0"
