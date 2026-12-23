"""An inference node's model artifacts, grouped by the deploy profile they belong to.

A model weight or a model image belongs to a deploy profile for one of two recorded
reasons, and to no other:

- the profile requested it on the node, by a download request or a deploy (the
  ``desired_inference_node_model_*_requests`` rows, kept after an undeploy);
- an inference service deployed from the profile runs a replica on the node whose
  deployment plan mounts or runs it (the replica's plan index rows).

One artifact may belong to several profiles, and then it is listed under each. An
artifact neither reason links to a profile is not linked, and says so. The grouping,
its order, and the verdicts the page shows (whether the catalog changed since the
request, whether an artifact can be removed and why not) are decided here; the page
renders them.
"""

import uuid
from collections.abc import Iterable
from datetime import datetime

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.catalog import summary_display_field
from control_plane.models import (
    DesiredInferenceNodeModelImageRequestRow,
    DesiredInferenceNodeCachedFileSetProfileRequestRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    ModelCatalogRow,
)

_STRICT = ConfigDict(extra="forbid", strict=True)


class DeployProfileKey(BaseModel):
    """A deploy profile an artifact is related to: its identity, its name, and
    whether an inference service deployed from it uses the artifact now."""

    model_config = _STRICT

    model_catalog_id: str
    deploy_profile_path: str
    # The name the page shows for it (the marker's display.name): the catalog's current
    # listing, or the name recorded when it was requested once the catalog no longer
    # lists it; None when neither carries one, and the page shows the id.
    deploy_profile_display_name: str | None
    # The line that tells apart profiles sharing a name ("NVFP4 · MTP" beside
    # "1M context · MTP", display.subtitle); None when the profile carries none.
    deploy_profile_display_subtitle: str | None
    # Whether an inference service deployed from this profile runs a replica on this
    # node that mounts or runs the artifact. A profile related to the artifact only
    # because it requested it (downloaded it, or was deployed and undeployed) is
    # False: related, not in use.
    in_use: bool


class ArtifactInferenceService(BaseModel):
    """One inference service whose replicas on this node need an artifact."""

    model_config = _STRICT

    inference_service_id: str
    # The deploy profile the service was deployed from.
    model_catalog_id: str | None
    deploy_profile_path: str
    # The model name clients reach the service by; None when the service has none.
    routing_model_id: str | None
    # This service's replicas on this inference node, sorted.
    inference_service_replica_ids: list[str]


class DeployProfileArtifactGroup(BaseModel):
    """One deploy profile and the artifacts of this inference node that belong to it."""

    model_config = _STRICT

    model_catalog_id: str
    deploy_profile_path: str
    deploy_profile_display_name: str | None
    deploy_profile_display_subtitle: str | None
    # Whether the profile's catalog still lists it: False after a catalog update
    # removed it, or when the catalog itself is gone.
    in_model_catalog: bool
    # The profile's content digest (the tree digest of its directory) at its latest
    # request on this node; None when the profile only reaches the node through a
    # deployed service.
    requested_deploy_profile_digest: str | None
    # The profile's content digest in its catalog now; None when the catalog no longer
    # lists it.
    current_deploy_profile_digest: str | None
    # Whether the profile's own files changed since the latest request: a change to
    # another profile of the catalog does not count. None when either digest is
    # unknown: an unknown is never reported as unchanged.
    deploy_profile_changed_since_request: bool | None
    # Keys into the inventory's ``model_weights_by_id`` and ``model_images_by_id``, in
    # the order the page lists them.
    model_weight_keys: list[str]
    model_image_ids: list[str]
    # The inference services deployed from this profile that run replicas on this node;
    # empty when the profile's artifacts are only downloaded here.
    inference_services: list[ArtifactInferenceService]


class ArtifactUsage(BaseModel):
    """Which deploy profiles one artifact is related to, and what uses it now.

    Two facts, kept apart: a profile is related to an artifact when it requested it
    or a service deployed from it runs it; an artifact is in use only by the
    inference services whose replicas on this node mount or run it now. Several
    profiles may be related while one, or none, uses it.
    """

    model_config = _STRICT

    # Every profile the artifact is related to, in the groups' order, each saying
    # whether it uses the artifact now.
    deploy_profiles: list[DeployProfileKey]
    # Every inference service whose replicas on this node need the artifact now.
    inference_services: list[ArtifactInferenceService]
    # Why the artifact cannot be removed now, in operator words with the next step;
    # None when it can be.
    removal_blocked_reason: str | None


class InferenceNodeArtifactGrouping(BaseModel):
    """The grouping of one inference node's artifacts."""

    model_config = _STRICT

    groups: list[DeployProfileArtifactGroup]
    unlinked_model_weight_keys: list[str]
    unlinked_model_image_ids: list[str]
    weight_usage_by_key: dict[str, ArtifactUsage]
    image_usage_by_id: dict[str, ArtifactUsage]


class _ProfileFacts(BaseModel):
    """What one (node, profile) pair collects while the rows are read."""

    model_config = ConfigDict(extra="forbid")

    weight_keys: set[str] = set()
    image_ids: set[str] = set()
    # (requested_at, profile digest, display name, subtitle) of the latest request.
    latest_request: tuple[datetime, str | None, str | None, str | None] | None = None
    inference_service_ids: set[str] = set()


def _removal_blocked_reason(
    what: str, inference_services: list[ArtifactInferenceService]
) -> str | None:
    """The operator's reason an artifact cannot be removed, naming what to undeploy."""
    if not inference_services:
        return None
    names = ", ".join(
        service.routing_model_id or service.inference_service_id for service in inference_services
    )
    noun = "inference service" if len(inference_services) == 1 else "inference services"
    pronoun = "it" if len(inference_services) == 1 else "them"
    return (
        f"{what} is used by the {noun} {names} on this inference node; undeploy "
        f"{pronoun} before removing it."
    )


def _services_sorted(
    services: dict[tuple[uuid.UUID, str], ArtifactInferenceService],
    inference_node_id: uuid.UUID,
    service_ids: Iterable[str],
) -> list[ArtifactInferenceService]:
    """One node's named services, by routing model id, then id."""
    return sorted(
        (services[(inference_node_id, service_id)] for service_id in service_ids),
        key=lambda service: (service.routing_model_id or "", service.inference_service_id),
    )


def _group_sort_key(group: DeployProfileArtifactGroup) -> tuple[str, str, str]:
    return (
        (group.deploy_profile_display_name or group.deploy_profile_path).lower(),
        group.model_catalog_id,
        group.deploy_profile_path,
    )


async def read_model_artifact_groupings(
    database_session: AsyncSession,
    weight_keys_by_inference_node_id: dict[uuid.UUID, list[str]],
    image_ids_by_inference_node_id: dict[uuid.UUID, list[str]],
) -> dict[uuid.UUID, InferenceNodeArtifactGrouping]:
    """Group every named node's desired artifacts by the deploy profiles they belong to.

    ``weight_keys_by_inference_node_id`` and ``image_ids_by_inference_node_id`` are the
    artifacts the inventory lists for each node; every key a group or a usage names is
    one of them.
    """
    inference_node_ids = sorted(
        set(weight_keys_by_inference_node_id) | set(image_ids_by_inference_node_id), key=str
    )
    facts: dict[uuid.UUID, dict[tuple[str, str], _ProfileFacts]] = {
        inference_node_id: {} for inference_node_id in inference_node_ids
    }
    snapshot_names: dict[tuple[str, str], tuple[datetime, str | None, str | None]] = {}

    def remember_request(
        inference_node_id: uuid.UUID,
        profile: tuple[str, str],
        requested_at: datetime,
        digest: str | None,
        display_name: str | None,
        subtitle: str | None,
    ) -> _ProfileFacts:
        entry = facts[inference_node_id].setdefault(profile, _ProfileFacts())
        if entry.latest_request is None or requested_at > entry.latest_request[0]:
            entry.latest_request = (requested_at, digest, display_name, subtitle)
        known = snapshot_names.get(profile)
        if display_name is not None and (known is None or requested_at > known[0]):
            snapshot_names[profile] = (requested_at, display_name, subtitle)
        return entry

    if inference_node_ids:
        for request_row in (
            await database_session.scalars(
                select(DesiredInferenceNodeCachedFileSetProfileRequestRow).where(
                    DesiredInferenceNodeCachedFileSetProfileRequestRow.inference_node_id.in_(
                        inference_node_ids
                    )
                )
            )
        ).all():
            remember_request(
                request_row.inference_node_id,
                (request_row.model_catalog_id, request_row.deploy_profile_path),
                request_row.requested_at,
                request_row.deploy_profile_digest,
                request_row.deploy_profile_display_name,
                request_row.deploy_profile_display_subtitle,
            ).weight_keys.add(f"{request_row.provider}/{request_row.cache_key}")
        for request_row in (
            await database_session.scalars(
                select(DesiredInferenceNodeModelImageRequestRow).where(
                    DesiredInferenceNodeModelImageRequestRow.inference_node_id.in_(
                        inference_node_ids
                    )
                )
            )
        ).all():
            remember_request(
                request_row.inference_node_id,
                (request_row.model_catalog_id, request_row.deploy_profile_path),
                request_row.requested_at,
                request_row.deploy_profile_digest,
                request_row.deploy_profile_display_name,
                request_row.deploy_profile_display_subtitle,
            ).image_ids.add(request_row.model_image_id)

    # The replicas on these nodes, with the profile their service was deployed from. A
    # removed replica waiting for its stop counts too: its engine still runs from the
    # artifacts until the node confirms the stop.
    replica_rows = (
        (
            await database_session.execute(
                select(
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                    DesiredInferenceServiceReplicaRow.inference_node_id,
                    DesiredInferenceServiceRow.inference_service_id,
                    DesiredInferenceServiceRow.routing_model_id,
                    DesiredInferenceServiceRow.model_catalog_id,
                    DesiredInferenceServiceRow.deploy_profile_path,
                )
                .join(
                    DesiredInferenceServiceRow,
                    DesiredInferenceServiceRow.inference_service_id
                    == DesiredInferenceServiceReplicaRow.inference_service_id,
                )
                .where(DesiredInferenceServiceReplicaRow.inference_node_id.in_(inference_node_ids))
            )
        )
        .tuples()
        .all()
        if inference_node_ids
        else []
    )
    replica_ids = [row[0] for row in replica_rows]
    weight_directories_by_replica_id: dict[str, list[str]] = {}
    image_ids_by_replica_id: dict[str, list[str]] = {}
    if replica_ids:
        for replica_id, directory in (
            await database_session.execute(
                select(
                    DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id,
                    DesiredInferenceServiceReplicaCachedFileSetMountRow.cached_file_set_path,
                ).where(
                    DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id.in_(
                        replica_ids
                    )
                )
            )
        ).tuples():
            weight_directories_by_replica_id.setdefault(replica_id, []).append(directory)
        for replica_id, model_image_id in (
            await database_session.execute(
                select(
                    DesiredInferenceServiceReplicaModelImageRow.inference_service_replica_id,
                    DesiredInferenceServiceReplicaModelImageRow.model_image_id,
                ).where(
                    DesiredInferenceServiceReplicaModelImageRow.inference_service_replica_id.in_(
                        replica_ids
                    )
                )
            )
        ).tuples():
            image_ids_by_replica_id.setdefault(replica_id, []).append(model_image_id)

    # (node, service id) -> the service's replicas on the node; and per artifact, the
    # services needing it.
    services: dict[tuple[uuid.UUID, str], ArtifactInferenceService] = {}
    services_by_weight: dict[tuple[uuid.UUID, str], set[str]] = {}
    services_by_image: dict[tuple[uuid.UUID, str], set[str]] = {}
    for (
        replica_id,
        inference_node_id,
        inference_service_id,
        routing_model_id,
        model_catalog_id,
        deploy_profile_path,
    ) in replica_rows:
        service = services.setdefault(
            (inference_node_id, inference_service_id),
            ArtifactInferenceService(
                inference_service_id=inference_service_id,
                model_catalog_id=model_catalog_id,
                deploy_profile_path=deploy_profile_path,
                routing_model_id=routing_model_id,
                inference_service_replica_ids=[],
            ),
        )
        service.inference_service_replica_ids.append(replica_id)
        # A profile in no catalog makes no group: its artifacts are listed without one,
        # each still naming the service that uses it.
        entry = (
            facts[inference_node_id].setdefault((model_catalog_id, deploy_profile_path), _ProfileFacts())
            if model_catalog_id is not None
            else _ProfileFacts()
        )
        entry.inference_service_ids.add(inference_service_id)
        for directory in weight_directories_by_replica_id.get(replica_id, []):
            entry.weight_keys.add(directory)
            services_by_weight.setdefault((inference_node_id, directory), set()).add(
                inference_service_id
            )
        for model_image_id in image_ids_by_replica_id.get(replica_id, []):
            entry.image_ids.add(model_image_id)
            services_by_image.setdefault((inference_node_id, model_image_id), set()).add(
                inference_service_id
            )
    for service in services.values():
        service.inference_service_replica_ids.sort()

    profiles = {profile for by_profile in facts.values() for profile in by_profile}
    listed_by_profile = await _catalog_facts(
        database_session, profiles
    )

    groupings: dict[uuid.UUID, InferenceNodeArtifactGrouping] = {}
    for inference_node_id in inference_node_ids:
        listed_weights = weight_keys_by_inference_node_id.get(inference_node_id, [])
        listed_images = image_ids_by_inference_node_id.get(inference_node_id, [])
        groups: list[DeployProfileArtifactGroup] = []
        for (model_catalog_id, deploy_profile_path), entry in facts[inference_node_id].items():
            weight_keys = [key for key in listed_weights if key in entry.weight_keys]
            image_ids = [image_id for image_id in listed_images if image_id in entry.image_ids]
            if not weight_keys and not image_ids and not entry.inference_service_ids:
                continue
            listing = listed_by_profile.get((model_catalog_id, deploy_profile_path))
            snapshot = snapshot_names.get((model_catalog_id, deploy_profile_path))
            current_digest: str | None = None
            if listing is not None:
                display_name, subtitle, current_digest = listing
            elif snapshot is not None:
                display_name, subtitle = snapshot[1], snapshot[2]
            else:
                display_name, subtitle = None, None
            requested_digest = entry.latest_request[1] if entry.latest_request else None
            groups.append(
                DeployProfileArtifactGroup(
                    model_catalog_id=model_catalog_id,
                    deploy_profile_path=deploy_profile_path,
                    deploy_profile_display_name=display_name,
                    deploy_profile_display_subtitle=subtitle,
                    in_model_catalog=listing is not None,
                    requested_deploy_profile_digest=requested_digest,
                    current_deploy_profile_digest=current_digest,
                    deploy_profile_changed_since_request=(
                        None
                        if requested_digest is None or current_digest is None
                        else requested_digest != current_digest
                    ),
                    model_weight_keys=weight_keys,
                    model_image_ids=image_ids,
                    inference_services=_services_sorted(
                        services, inference_node_id, entry.inference_service_ids
                    ),
                )
            )
        groups.sort(key=_group_sort_key)

        def usage(
            what: str,
            in_group: list[DeployProfileArtifactGroup],
            service_ids: set[str],
        ) -> ArtifactUsage:
            inference_services = _services_sorted(services, inference_node_id, service_ids)
            profiles_in_use = {
                (service.model_catalog_id, service.deploy_profile_path)
                for service in inference_services
            }
            return ArtifactUsage(
                deploy_profiles=[
                    DeployProfileKey(
                        model_catalog_id=group.model_catalog_id,
                        deploy_profile_path=group.deploy_profile_path,
                        deploy_profile_display_name=group.deploy_profile_display_name,
                        deploy_profile_display_subtitle=group.deploy_profile_display_subtitle,
                        in_use=(group.model_catalog_id, group.deploy_profile_path)
                        in profiles_in_use,
                    )
                    for group in in_group
                ],
                inference_services=inference_services,
                removal_blocked_reason=_removal_blocked_reason(what, inference_services),
            )

        weight_usage_by_key = {
            key: usage(
                "This model weight",
                [group for group in groups if key in group.model_weight_keys],
                services_by_weight.get((inference_node_id, key), set()),
            )
            for key in listed_weights
        }
        image_usage_by_id = {
            image_id: usage(
                "This container image",
                [group for group in groups if image_id in group.model_image_ids],
                services_by_image.get((inference_node_id, image_id), set()),
            )
            for image_id in listed_images
        }
        groupings[inference_node_id] = InferenceNodeArtifactGrouping(
            groups=groups,
            unlinked_model_weight_keys=[
                key for key in listed_weights if not weight_usage_by_key[key].deploy_profiles
            ],
            unlinked_model_image_ids=[
                image_id
                for image_id in listed_images
                if not image_usage_by_id[image_id].deploy_profiles
            ],
            weight_usage_by_key=weight_usage_by_key,
            image_usage_by_id=image_usage_by_id,
        )
    return groupings


async def _catalog_facts(
    database_session: AsyncSession, profiles: set[tuple[str, str]]
) -> dict[tuple[str, str], tuple[str | None, str | None, str]]:
    """Each profile its catalog still lists: its name, subtitle and content digest. A
    catalog whose state could not be built lists none (its failure is reported, and the
    model list says so)."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    if not profiles:
        return {}
    listed = await model_catalog_built_states.deploy_profiles_of(
        database_session, {model_catalog_id for model_catalog_id, _path in profiles}, skip_failed=True, wait_for_current=False
    )
    return {
        key: (
            summary_display_field(profile.summary, "name"),
            summary_display_field(profile.summary, "subtitle"),
            profile.deploy_profile_digest,
        )
        for key, profile in listed.items()
        if key in profiles
    }


async def read_expected_deploy_profile_artifacts(
    database_session: AsyncSession, profiles: set[tuple[str, str]]
) -> dict[tuple[str, str], tuple[set[str], set[str]]]:
    """The weight keys and image ids each named profile lists in its catalog now.

    From the catalog's built state of the profile, the listing's own ``sources`` and
    ``images``. A profile its catalog no longer lists, or lists as invalid, is absent:
    nothing says what it would need, so it is never judged complete.
    """
    from control_plane.model_catalog_built_state import model_catalog_built_states

    if not profiles:
        return {}
    listed = await model_catalog_built_states.deploy_profiles_of(
        database_session, {model_catalog_id for model_catalog_id, _path in profiles}, skip_failed=True, wait_for_current=False
    )
    expected: dict[tuple[str, str], tuple[set[str], set[str]]] = {}
    for key, profile in listed.items():
        if key not in profiles or not profile.valid or profile.summary is None:
            continue
        summary = profile.summary
        expected[key] = (
            {
                f"{source['provider']}/{source['model_weights_cache_key']}"
                for source in summary.get("sources", [])
            },
            {image["model_image_id"] for image in summary.get("images", [])},
        )
    return expected
