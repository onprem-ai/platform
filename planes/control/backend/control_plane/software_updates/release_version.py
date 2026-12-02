"""The release vocabulary, parsed once, at the boundary where a version enters.

One release identity in the two-shape vocabulary every release string speaks
— the stable shape X.Y.Z and the candidate shape X.Y.Z-rc.N — carried as a
type so no comparison can grab the wrong field or accept a malformed string
silently. This is the control plane's sibling of the lifecycle manager's
``internal/version.ReleaseVersion``; the two share the vocabulary (the
release process's: VERSION.toml at the repository root, bare
vX.Y.Z[-rc.N] tags, nothing else) and the same reason to exist: the
version-management bugs this type makes impossible were all string
comparisons against the wrong field or the wrong shape.
"""

import re

from pydantic import BaseModel, model_validator

_RELEASE_PATTERN = re.compile(r"^(\d+)\.(\d+)\.(\d+)(?:-rc\.(\d+))?$")
#: What the Go sibling's ``strconv.ParseUint(..., 32)`` accepts, per component.
_MAXIMUM_COMPONENT = 4_294_967_295


class ReleaseVersion(BaseModel):
    """One parsed, validated release identity.

    ``exact`` is the exact spelling ("3.1.0" or "3.1.0-rc.3"): what a pin
    names and what the release manifest's ``release`` field carries.
    ``stable_base`` is the clean number underneath; ``base_tuple`` compares
    ranges. Frozen and compared by value, so two parses of one spelling are
    equal.
    """

    model_config = {"frozen": True}

    exact: str

    @model_validator(mode="before")
    @classmethod
    def _parse_the_vocabulary(cls, value: object) -> dict[str, str]:
        spelling: object
        if isinstance(value, ReleaseVersion):
            return {"exact": value.exact}
        if isinstance(value, str):
            spelling = value.strip()
        elif isinstance(value, dict) and set(value) == {"exact"}:
            # The kwargs construction (ReleaseVersion(exact="3.1.0")) and
            # pydantic's own re-validation pass the field dict; its string
            # goes through the same vocabulary.
            spelling = value["exact"]
            if not isinstance(spelling, str):
                raise ValueError(cls._vocabulary_message(spelling))
        else:
            raise ValueError(cls._vocabulary_message(value))
        match = _RELEASE_PATTERN.fullmatch(str(spelling))
        if match is None:
            raise ValueError(
                f"{spelling!r} is not a release version: the vocabulary is "
                "X.Y.Z (a stable release, for example 3.1.0) or X.Y.Z-rc.N "
                "(a release candidate, for example 3.1.0-rc.3); anything "
                "else is refused"
            )
        # The same 32-bit bounds the Go sibling's strconv.ParseUint(_, _, 32)
        # enforces on the node: a component past the range parses here and is
        # refused there, and one vocabulary must answer the same on both
        # planes or a pin the control plane accepted cannot be applied.
        for component in match.groups():
            if component is not None and int(component) > _MAXIMUM_COMPONENT:
                raise ValueError(
                    f"{spelling!r} is not a release version: every number in "
                    "the vocabulary is a 32-bit unsigned number (at most "
                    f"{_MAXIMUM_COMPONENT}), on this control plane and on the "
                    "inference node alike"
                )
        return {"exact": str(spelling)}

    @staticmethod
    def _vocabulary_message(value: object) -> str:
        return (
            "a release version must be a string in the two-shape "
            "vocabulary: X.Y.Z (a stable release, for example 3.1.0) or "
            "X.Y.Z-rc.N (a release candidate, for example 3.1.0-rc.3)"
        )

    @property
    def stable_base(self) -> str:
        """The clean X.Y.Z underneath: ``3.1.0`` for both shapes of 3.1.0."""
        return self.exact.split("-", 1)[0]

    @property
    def is_candidate(self) -> bool:
        """Whether this is the rc shape."""
        return "-rc." in self.exact

    @property
    def release_order(self) -> tuple[int, int, int, int, int]:
        """Where this release stands among all releases, oldest first: the stable base,
        then every candidate of it before the stable release itself (3.1.0-rc.1 <
        3.1.0-rc.2 < 3.1.0 < 3.1.1-rc.1). Used to tell whether an offered release is
        newer than the one running."""
        major, minor, patch = self.base_tuple
        if self.is_candidate:
            return major, minor, patch, 0, int(self.exact.rsplit(".", 1)[1])
        return major, minor, patch, 1, 0

    @property
    def base_tuple(self) -> tuple[int, int, int]:
        """The stable base's three numbers, for range comparisons; the
        candidate number never takes part in ordering (rc.3 of 3.1.0 is not
        "after" 3.1.0)."""
        major, minor, patch = self.stable_base.split(".")
        return int(major), int(minor), int(patch)
