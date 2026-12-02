"""The checker over a whole catalog's content: one report per deploy profile.

Catalog push (and its dry run) answers these reports, and the shipped catalog's sweep
asserts on them. A catalog's content is a map of catalog-relative paths to bytes; a
profile is a directory holding one ai-deploy marker, its files read relative to it.
"""

from __future__ import annotations

import posixpath

from pydantic import BaseModel, ConfigDict

from control_plane.ai_deploy_profiles import AI_DEPLOY_MARKER_FILENAMES
from control_plane.catalog_git import repository_path
from control_plane.deploy_profile_checks.registry import check_profile
from control_plane.deploy_profile_checks.report import CheckReport
from control_plane.hardware_catalog import HardwareCatalog


class ProfileCheck(BaseModel):
    """One deploy profile's report, under the deploy profile path the catalog lists it by."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    deploy_profile_path: str
    #: The profile directory relative to the catalog root.
    directory: str
    report: CheckReport


def profile_directories(
    files: dict[str, bytes], git_subdirectory: str | None = None
) -> dict[str, str]:
    """Every directory holding a marker (relative to the catalog root), by the deploy
    profile path the catalog lists it by: its path from the repository's root. A marker
    at the catalog root has no directory of its own and is the import's to refuse."""
    directories: dict[str, str] = {}
    for path in sorted(files):
        if posixpath.basename(path) not in AI_DEPLOY_MARKER_FILENAMES:
            continue
        directory = posixpath.dirname(path)
        if directory:
            directories[repository_path(directory, git_subdirectory)] = directory
    return directories


def files_of_profile(files: dict[str, bytes], directory: str) -> dict[str, bytes]:
    """The files under one profile directory, by their path relative to it."""
    prefix = directory + "/"
    return {path[len(prefix) :]: data for path, data in files.items() if path.startswith(prefix)}


def files_of_loaded_profile(loaded: object) -> dict[str, bytes]:
    """The files of a profile loaded for a deploy (``catalog.LoadedAiDeployProfile``),
    by their path relative to the profile: the marker, the compose file, and the
    container files it sends -- what the deploy sends, not the whole profile, so a
    check of them passes ``whole_profile=False``."""
    return {
        loaded.marker_file_name: loaded.marker_bytes,  # type: ignore[attr-defined]
        loaded.compose_relative_path: loaded.compose_bytes,  # type: ignore[attr-defined]
        **loaded.container_files,  # type: ignore[attr-defined]
    }


async def check_catalog(
    files: dict[str, bytes],
    hardware_catalog: HardwareCatalog | None,
    git_subdirectory: str | None = None,
) -> list[ProfileCheck]:
    """One report per deploy profile in a catalog's content, in path order, its GPUs
    looked up in ``hardware_catalog`` (None: the rules that need it say they did not
    run)."""
    checks: list[ProfileCheck] = []
    for deploy_profile_path, directory in sorted(
        profile_directories(files, git_subdirectory).items(), key=lambda item: item[1]
    ):
        report = await check_profile(
            files_of_profile(files, directory),
            deploy_profile_path=deploy_profile_path,
            hardware_catalog=hardware_catalog,
            catalog_directory=directory,
        )
        checks.append(
            ProfileCheck(deploy_profile_path=deploy_profile_path, directory=directory, report=report)
        )
    return checks


__all__ = [
    "ProfileCheck",
    "check_catalog",
    "files_of_loaded_profile",
    "files_of_profile",
    "profile_directories",
]
