"""One deploy profile's files, read once, for every rule.

The checker is a pure function of the profile's files: a map of paths relative to the
profile directory to their bytes (``ai-deploy.yaml``, ``compose.yaml``, ``api/...``,
``container-files/...``). Nothing here reads a database or object storage; the caller (catalog
import, push, the deploy, the check route) supplies the files it already holds.

Reading is separate from judging: ``read_profile`` parses what can be parsed and keeps
the reason for what cannot, and the rules decide what that means. The parsers are the
format's own (``ai_deploy_schema``, ``ai_deploy_profiles``, ``ai_deploy_compose``); the
checker never re-implements them.
"""

from __future__ import annotations

import re
from typing import Any

import yaml
from pydantic import BaseModel, ConfigDict

from control_plane.ai_deploy_compose import (
    AiDeployComposeError,
    ComposeProfileDocument,
    parse_compose_profile,
)
from control_plane.ai_deploy_profiles import (
    AI_DEPLOY_MARKER_FILENAMES,
    AiDeployProfileDocument,
    AiDeployProfileError,
    compose_file_path,
    parse_ai_deploy_profile,
    parse_compose_file,
)
from control_plane.ai_deploy_schema import load_profile_yaml


class ProfileFiles(BaseModel):
    """A profile's files and what could be read from them.

    ``document`` and ``compose_profile`` are set when they parsed; ``marker_error`` and
    ``compose_error`` carry the complete reason when they did not. A rule that needs a
    parse that failed does not run, and says so.
    """

    model_config = ConfigDict(extra="forbid", frozen=True, arbitrary_types_allowed=True)

    deploy_profile_path: str | None
    #: The profile directory relative to the catalog root
    #: (``nvidia-rtx-pro-6000-blackwell/gemma``), when the
    #: caller read the profile from a catalog; None for files sent on their own.
    catalog_directory: str | None = None
    files: dict[str, bytes]
    #: The profile's other files, known by name only: a catalog build reads the files a
    #: rule or the summary reads by content and leaves the rest (``journal/``,
    #: ``licenses/``, ``README.md``) unread. A rule about every file's name sees both
    #: (``all_file_names``); no rule reads these files' content.
    other_file_names: frozenset[str] = frozenset()
    #: True when ``files`` is the whole profile directory (push, import, the check
    #: route); False when it is only what a deploy sends (the marker, the compose file
    #: and the container files it sends), so a rule about other files cannot run.
    whole_profile: bool
    marker_path: str | None
    #: The marker as YAML, before the schema: for rules that need the raw text's lines.
    marker_text: str | None
    #: The marker as a plain YAML object, before the schema (a profile's document view
    #: shows it as written); None when it is not one.
    marker_document: dict[str, Any] | None
    document: AiDeployProfileDocument | None
    marker_error: str | None
    compose_path: str | None
    compose_text: str | None
    #: The compose file as plain YAML, before the subset (images, commands as written).
    compose_document: dict[str, Any] | None
    compose_profile: ComposeProfileDocument | None
    compose_error: str | None

    @property
    def all_file_names(self) -> list[str]:
        """Every file of the profile by its relative path, sorted: the files read and
        the ones known by name only."""
        return sorted({*self.files, *self.other_file_names})


def read_profile(
    files: dict[str, bytes],
    deploy_profile_path: str | None = None,
    *,
    whole_profile: bool = True,
    catalog_directory: str | None = None,
    other_file_names: frozenset[str] = frozenset(),
) -> ProfileFiles:
    """Parse a profile's files as far as they parse; never raises for the profile's own
    defects (each becomes a reason a rule reports)."""
    markers = [name for name in AI_DEPLOY_MARKER_FILENAMES if name in files]
    marker_path = markers[0] if len(markers) == 1 else None
    marker_text: str | None = None
    marker_document: dict[str, Any] | None = None
    document: AiDeployProfileDocument | None = None
    marker_error: str | None = None
    if not markers:
        marker_error = (
            "the profile has no marker file; add ai-deploy.yaml (or its .yml/.json "
            "spelling) to the profile directory"
        )
    elif len(markers) > 1:
        marker_error = (
            "the profile has more than one marker file (" + ", ".join(markers) + "); "
            "keep exactly one"
        )
    else:
        assert marker_path is not None
        marker_text = files[marker_path].decode("utf-8", "replace")
        try:
            marker = load_profile_yaml(files[marker_path])
            if not isinstance(marker, dict):
                raise AiDeployProfileError("the ai-deploy marker must be a YAML object")
            marker_document = marker
            document = parse_ai_deploy_profile(marker)
        except (yaml.YAMLError, ValueError, TypeError, AiDeployProfileError) as error:
            marker_error = str(error)

    compose_path: str | None = None
    compose_text: str | None = None
    compose_document: dict[str, Any] | None = None
    compose_profile: ComposeProfileDocument | None = None
    compose_error: str | None = None
    if document is not None:
        compose_path = compose_file_path(document)
        if compose_path not in files:
            compose_error = (
                f"runtime.compose names the compose file {compose_path!r}, which is not "
                "part of the profile's content; a profile ships its compose file beside "
                "its marker"
            )
        else:
            compose_bytes = files[compose_path]
            compose_text = compose_bytes.decode("utf-8", "replace")
            try:
                compose_document = parse_compose_file(compose_bytes, compose_path)
                compose_profile = parse_compose_profile(compose_bytes, compose_path)
            except (AiDeployProfileError, AiDeployComposeError) as error:
                compose_error = str(error)
    return ProfileFiles(
        deploy_profile_path=deploy_profile_path,
        catalog_directory=catalog_directory,
        files=files,
        other_file_names=other_file_names,
        whole_profile=whole_profile,
        marker_path=marker_path,
        marker_text=marker_text,
        marker_document=marker_document,
        document=document,
        marker_error=marker_error,
        compose_path=compose_path,
        compose_text=compose_text,
        compose_document=compose_document,
        compose_profile=compose_profile,
        compose_error=compose_error,
    )


class UnreadableProfileError(Exception):
    """A profile's files cannot be read as a profile: the marker does not parse or match
    its schema, or the compose file it names is missing or outside the compose subset.
    The message is the checker's own reason (``marker.schema``, ``compose.subset``)."""


class ReadableProfile(BaseModel):
    """A profile whose marker and compose file both read: what every reader of a
    profile works with once the checker has said it can be read."""

    model_config = ConfigDict(extra="forbid", frozen=True, arbitrary_types_allowed=True)

    files: ProfileFiles
    document: AiDeployProfileDocument
    marker_document: dict[str, Any]
    compose_path: str
    compose_document: dict[str, Any]
    compose_profile: ComposeProfileDocument


def readable_profile(files: dict[str, bytes], deploy_profile_path: str | None = None) -> ReadableProfile:
    """The one judgement of whether a profile can be read at all, and the parse when it
    can. Every reader -- catalog import, the deploy, the document view -- reads a profile
    here; nothing else parses a marker or a compose file to decide it.

    ``files`` are the profile's files by profile-relative path; only the marker and the
    compose file are needed. Raises ``UnreadableProfileError`` with the reason the
    checker's ``marker.schema`` or ``compose.subset`` rule reports.
    """
    profile = read_profile(files, deploy_profile_path, whole_profile=False)
    if profile.marker_error is not None:
        raise UnreadableProfileError(profile.marker_error)
    if profile.compose_error is not None:
        raise UnreadableProfileError(profile.compose_error)
    assert profile.document is not None and profile.marker_document is not None
    assert profile.compose_path is not None and profile.compose_document is not None
    assert profile.compose_profile is not None
    return ReadableProfile(
        files=profile,
        document=profile.document,
        marker_document=profile.marker_document,
        compose_path=profile.compose_path,
        compose_document=profile.compose_document,
        compose_profile=profile.compose_profile,
    )


def line_of(text: str | None, pattern: str) -> int | None:
    """The 1-based line of the first match of ``pattern`` in ``text``, or None."""
    if text is None:
        return None
    match = re.search(pattern, text, re.MULTILINE)
    if match is None:
        return None
    return text.count("\n", 0, match.start()) + 1


__all__ = [
    "ProfileFiles",
    "ReadableProfile",
    "UnreadableProfileError",
    "line_of",
    "read_profile",
    "readable_profile",
]
