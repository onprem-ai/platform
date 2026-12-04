"""Rules about where a profile's files sit in their catalog."""

from __future__ import annotations

from control_plane.deploy_profile_checks.profile_files import ProfileFiles
from control_plane.deploy_profile_checks.registry import (
    DeployContext,
    RuleNotApplicable,
    rule,
)
from control_plane.deploy_profile_checks.report import Problem, Severity
from control_plane.document_object_store import CATALOG_FILE_PATH_MAX_BYTES

#: The longest path a report names in full; a longer one is shown by its beginning.
_SHOWN_PATH_CHARACTERS = 120


@rule("catalog.path-length", "Every file's path in the catalog fits in object storage")
def paths_fit_in_object_storage(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    if profile.catalog_directory is None:
        raise RuleNotApplicable(
            "the profile was not read from a catalog, so its files' paths in one are not "
            "known"
        )
    problems: list[Problem] = []
    for relative in profile.all_file_names:
        catalog_path = f"{profile.catalog_directory}/{relative}"
        length = len(catalog_path.encode("utf-8"))
        if length <= CATALOG_FILE_PATH_MAX_BYTES:
            continue
        shown = (
            catalog_path
            if len(catalog_path) <= _SHOWN_PATH_CHARACTERS
            else f"{catalog_path[:_SHOWN_PATH_CHARACTERS]}..."
        )
        problems.append(
            Problem(
                rule_id="catalog.path-length",
                severity=Severity.ERROR,
                file=relative,
                line=None,
                message=(
                    f"The file's path in the catalog, {shown!r}, is {length} bytes, more "
                    f"than the {CATALOG_FILE_PATH_MAX_BYTES} a catalog file's path can "
                    "have: the control plane stores each file under its path, and "
                    "object storage refuses a longer name, so the catalog cannot be "
                    "imported"
                ),
                next_step=(
                    "Shorten the profile's directory names or the file's name, or "
                    "nest the profile less deeply in the catalog."
                ),
            )
        )
    return problems
