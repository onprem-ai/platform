"""The check counts the model listing draws its warning triangles from.

A report is never stored (#186). The listing still needs, per profile, whether its
report has errors or warnings, and running every rule over every profile's files on
every page load would read the whole catalog from object storage each time. So a
control-plane backend instance keeps the counts in memory, keyed by what fully decides
them: the catalog, the revision the files were read at (immutable), the profile, the
checker's rule set (a release that changes a rule changes the key), and the hardware
catalog the GPU rules look products up in (an import that changes it changes the key). This is scratch
-- losing it costs one recomputation, never a record -- and nothing else reads it.
"""

from __future__ import annotations

import hashlib

from pydantic import BaseModel, ConfigDict

from control_plane.deploy_profile_checks.catalog import files_of_profile
from control_plane.deploy_profile_checks.registry import check_profile, registered_rules
from control_plane.document_object_store import DocumentObjectStore, model_catalog_object_key
from control_plane.hardware_catalog import HardwareCatalog

#: Entries kept at most; the oldest is dropped beyond it (a catalog holds tens of
#: profiles and a deployment a few catalogs).
MAXIMUM_ENTRIES = 4096


class CheckCounts(BaseModel):
    """How many errors and warnings one profile's report holds."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    errors: int
    warnings: int


def checker_version() -> str:
    """A digest of the rule set: rule ids and titles, in registry order. A release that
    adds, removes or renames a rule gets new counts."""
    material = "\n".join(f"{rule.rule_id}\t{rule.title}" for rule in registered_rules())
    return hashlib.sha256(material.encode()).hexdigest()[:16]


def hardware_catalog_digest(hardware_catalog: HardwareCatalog) -> str:
    """A digest of the hardware catalog's content, for the counts' key."""
    return hashlib.sha256(hardware_catalog.model_dump_json().encode()).hexdigest()[:16]


_counts: dict[tuple[str, str, str, str, str], CheckCounts] = {}


async def check_counts(
    object_store: DocumentObjectStore,
    *,
    model_catalog_id: str,
    model_catalog_revision_id: str,
    deploy_profile_path: str,
    marker_path: str,
    hardware_catalog: HardwareCatalog,
    hardware_catalog_key: str,
) -> CheckCounts:
    """One listed profile's error and warning counts, computed once per revision.

    ``hardware_catalog_key`` is ``hardware_catalog_digest(hardware_catalog)``, computed
    once by the caller for the whole listing."""
    key = (
        model_catalog_id,
        model_catalog_revision_id,
        deploy_profile_path,
        checker_version(),
        hardware_catalog_key,
    )
    cached = _counts.get(key)
    if cached is not None:
        return cached
    directory = marker_path.rsplit("/", 1)[0]
    prefix = model_catalog_object_key(model_catalog_id, model_catalog_revision_id, f"{directory}/")
    sizes = await object_store.list_keys_with_sizes(prefix)
    files = {
        f"{directory}/{relative}": await object_store.read_object(prefix + relative)
        for relative in sorted(sizes)
    }
    report = await check_profile(
        files_of_profile(files, directory),
        deploy_profile_path=deploy_profile_path,
        hardware_catalog=hardware_catalog,
        catalog_directory=directory,
    )
    counts = CheckCounts(errors=len(report.errors), warnings=len(report.warnings))
    if len(_counts) >= MAXIMUM_ENTRIES:
        _counts.pop(next(iter(_counts)))
    _counts[key] = counts
    return counts


def forget_check_counts() -> None:
    """Drop every cached count (tests)."""
    _counts.clear()


__all__ = [
    "CheckCounts",
    "check_counts",
    "checker_version",
    "forget_check_counts",
    "hardware_catalog_digest",
]
