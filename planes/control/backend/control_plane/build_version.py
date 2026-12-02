"""The version the control-plane backend instance reports about itself.

An installed control plane reports the exact release it runs, from the record onprem-ai-ctl
writes at every install, update and return to the previous release (state/release.json,
mounted read-only at INSTALLED_RELEASE_FILE): the candidate 3.1.0-rc.2 reads as 3.1.0-rc.2.
The package metadata cannot say so: a release candidate's package carries the base version
(3.1.0) that every candidate of it shares.

Where no installer ran (a development checkout), the package's own version is reported: the
release tag's, which `planes/control/backend/pyproject.toml` carries and the installed
distribution metadata records, so nothing here repeats it as a literal.

The record is read at each call, not once: a return to the previous release rewrites it while
this process runs only until its container is replaced, and the read is one small local file.
"""

import importlib.metadata
import json
import logging
from pathlib import Path

from pydantic import BaseModel, ConfigDict

# The distribution name of the control-plane artifact.
CONTROL_PLANE_DISTRIBUTION_NAME = "onprem-ai-control-plane"
UNREPORTED_BUILD_VERSION = "unknown"


logger = logging.getLogger("uvicorn.error")


def installed_build_version() -> str:
    """The release this control plane runs: the installed release's record when the
    deployment mounts it, else the version of the control-plane package."""
    from control_plane.config import settings

    if settings.installed_release_file:
        recorded = recorded_release(Path(settings.installed_release_file))
        if recorded is not None:
            return recorded
    return package_version()


def package_version() -> str:
    """The version of the control-plane package this process is running from."""
    try:
        return importlib.metadata.version(CONTROL_PLANE_DISTRIBUTION_NAME)
    except importlib.metadata.PackageNotFoundError:
        return UNREPORTED_BUILD_VERSION


def recorded_release(path: Path) -> str | None:
    """The exact release the installed release's record names; None, with the reason in
    the log, when the record is missing or unreadable, and the package's version stands."""
    try:
        record = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return None
    except (OSError, ValueError) as error:
        logger.warning(
            "The installed release's record %s cannot be read (%s: %s); the control plane "
            "reports its package's version instead.",
            path,
            type(error).__name__,
            error,
        )
        return None
    release = record.get("release") if isinstance(record, dict) else None
    if not isinstance(release, str) or not release.strip():
        logger.warning(
            "The installed release's record %s names no release; the control plane reports "
            "its package's version instead.",
            path,
        )
        return None
    return release.strip()


class ControlPlaneVersionResponse(BaseModel):
    """What the control-plane backend instance that answered says its own version is.

    An inference node reports its version per node on the Servers page; this is the other plane's
    number, and the two are allowed to differ while an upgrade is in progress.
    """

    model_config = ConfigDict(strict=True, extra="forbid")

    control_plane_version: str
    #: True when this control plane runs from a development checkout
    #: (CONTROL_PLANE_DEVELOPMENT_CHECKOUT=1, set by the development stack alone); the
    #: page then labels the version "dev".
    development_checkout: bool
    #: Every flagged feature by name, on or off for this control plane
    #: (control_plane.feature_flags); a feature not listed is always on.
    features: dict[str, bool]

