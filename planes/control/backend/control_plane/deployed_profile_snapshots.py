"""Deployed profile snapshots: the whole deploy profile directory an inference service
runs, kept so the service never depends on its catalog again.

When a service is deployed, every file of its deploy profile's directory (the marker,
the compose file, container files, smoke test files, journal, licenses) is stored once
under ``deployed-profile-snapshots/<digest>/<path>``, the digest being the directory's
tree digest (``control_plane.tree_digest``), with the operator's file replacements of
that deploy applied (control_plane.deploy_profile_file_replacements): the catalog's
profile is the template, the snapshot is the service's own copy. The service row names
it (``desired_inference_services.deployed_profile_snapshot_digest``) beside the catalog
profile it was made from (``deploy_profile_digest``); the two differ exactly when the
profile was edited at deploy. Everything a running
service needs of its profile later -- a replica added to it, its smoke test -- is read
from the snapshot, never from the catalog, so a catalog can be removed or pointed
elsewhere while its models keep running and growing.

A snapshot is immutable and content-addressed: the same directory deployed twice is
stored once, and its digest says whether two deployments ran the same profile. Like a
deployment plan, it is a document in object storage, byte for byte; PostgreSQL holds
only its digest.
"""

import asyncio
import posixpath

from control_plane.document_object_store import (
    DocumentObjectKeyNotFound,
    DocumentObjectStore,
    model_catalog_object_key,
)
from control_plane.tree_digest import tree_digest

DEPLOYED_PROFILE_SNAPSHOTS_OBJECT_STORAGE_PREFIX = "deployed-profile-snapshots/"
#: The largest profile directory a snapshot keeps: profiles are compose files, markers,
#: small container files and notes; model weights never live in a profile.
MAX_DEPLOYED_PROFILE_SNAPSHOT_BYTES = 64 * (1 << 20)


class DeployedProfileSnapshotError(Exception):
    """A snapshot cannot be taken or read; the message is the complete reason."""


def deployed_profile_snapshot_prefix(deployed_profile_snapshot_digest: str) -> str:
    return f"{DEPLOYED_PROFILE_SNAPSHOTS_OBJECT_STORAGE_PREFIX}{deployed_profile_snapshot_digest}/"


async def read_catalog_profile_directory(
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    model_catalog_revision_id: str,
    profile_directory: str,
) -> dict[str, bytes]:
    """Every file of one profile directory in one stored catalog revision, by its path
    relative to the profile directory."""
    relative = f"{profile_directory}/" if profile_directory else ""
    prefix = model_catalog_object_key(model_catalog_id, model_catalog_revision_id, relative)
    sizes = await object_store.list_keys_with_sizes(prefix)
    total = sum(sizes.values())
    if total > MAX_DEPLOYED_PROFILE_SNAPSHOT_BYTES:
        raise DeployedProfileSnapshotError(
            f"The deploy profile in {profile_directory or 'the catalog root'!r} holds {total} "
            f"bytes, more than the {MAX_DEPLOYED_PROFILE_SNAPSHOT_BYTES} the control plane "
            "keeps of a deployed profile; keep large files out of the profile directory."
        )
    return {name: await object_store.read_object(prefix + name) for name in sorted(sizes)}


async def store_deployed_profile_snapshot(
    object_store: DocumentObjectStore, files: dict[str, bytes]
) -> str:
    """Store one profile directory as a snapshot, once; its digest. A file already
    stored with the same size is not written again: the key is the content's."""
    digest = await asyncio.to_thread(tree_digest, files)
    prefix = deployed_profile_snapshot_prefix(digest)
    held = await object_store.list_keys_with_sizes(prefix)
    for path, content in sorted(files.items()):
        if held.get(path) != len(content):
            await object_store.write_object(prefix + path, content)
    return digest


async def read_deployed_profile_snapshot(
    object_store: DocumentObjectStore, deployed_profile_snapshot_digest: str
) -> dict[str, bytes]:
    """Every file of one snapshot, by its path relative to the profile directory."""
    prefix = deployed_profile_snapshot_prefix(deployed_profile_snapshot_digest)
    sizes = await object_store.list_keys_with_sizes(prefix)
    if not sizes:
        raise DeployedProfileSnapshotError(
            f"The deployed profile snapshot {deployed_profile_snapshot_digest} is not in "
            "object storage. This is a defect, not something you did; an error report has "
            "been generated, so contact support with its id."
        )
    try:
        return {name: await object_store.read_object(prefix + name) for name in sorted(sizes)}
    except DocumentObjectKeyNotFound as exc:
        raise DeployedProfileSnapshotError(
            f"A file of the deployed profile snapshot {deployed_profile_snapshot_digest} "
            f"is missing from object storage ({exc}). This is a defect; an error report has "
            "been generated, so contact support with its id."
        ) from exc


def snapshot_relative(path: str, profile_directory: str) -> str:
    """A catalog path as the snapshot names it: relative to the profile directory."""
    return posixpath.relpath(path, profile_directory) if profile_directory else path
