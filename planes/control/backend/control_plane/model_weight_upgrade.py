"""Release 5.0's redeploy of replicas whose model weights were renamed.

Migration 0109 renamed every desired model weight by its model weights cache key. A
replica's deployment plan is a document rendered once at deploy time, so a replica
deployed before 5.0 still mounts the directory under its earlier name, which no desired
model weight names any more: its inference node removes that directory, and the
replica could not start again. At start, the control plane replaces each such replica
by a new one on the same inference node and GPUs, rendered from the deploy profile at
its catalog's current revision (the revision the service was deployed from was written
in the earlier profile format, which this release does not read), exactly as
``set-replicas`` replaces a replica. Each replacement is audited.

A service whose profile cannot be rendered any more (the catalog no longer lists it, or
its current revision is not valid) keeps its replicas and gets one error report naming
it and the reason: an operator deploys it again once the catalog is fixed.
"""

import logging
import uuid
from datetime import UTC, datetime

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.atomicity import advisory_transaction_lock
from control_plane.audit import AuditTarget, AuditTrigger, SystemActor, record_audit
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.models import (
    DesiredInferenceNodeCachedFileSetRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
)

logger = logging.getLogger("uvicorn.error")

# One lock per service: the instance that holds it re-reads which of the service's
# replicas are still stale inside its own transaction, so a second instance that
# waited for it finds nothing left to replace.
_LOCK_KEY_PREFIX = "model-weight-upgrade:redeploy-renamed-replicas:"
_TRIGGER = AuditTrigger(kind="internal", context={"function": "control_plane.model_weight_upgrade"})
UPGRADE_REDEPLOY_FAILED_CODE = "model-weight-upgrade-redeploy-failed"


async def _replicas_with_renamed_weights(
    database_session: AsyncSession,
) -> dict[str, list[DesiredInferenceServiceReplicaRow]]:
    """Every running replica whose plan mounts a directory no desired model weight of
    its inference node names, grouped by inference service."""
    desired = {
        (inference_node_id, f"{provider}/{cache_key}")
        for inference_node_id, provider, cache_key in (
            await database_session.execute(
                select(
                    DesiredInferenceNodeCachedFileSetRow.inference_node_id,
                    DesiredInferenceNodeCachedFileSetRow.provider,
                    DesiredInferenceNodeCachedFileSetRow.cache_key,
                )
            )
        ).tuples().all()
    }
    replicas = {
        replica.inference_service_replica_id: replica
        for replica in (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow).where(
                    DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None)
                )
            )
        ).all()
    }
    stale: dict[str, list[DesiredInferenceServiceReplicaRow]] = {}
    for replica_id, directory in (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaCachedFileSetMountRow.cached_file_set_path,
            )
        )
    ).tuples().all():
        replica = replicas.get(replica_id)
        if replica is None or (replica.inference_node_id, directory) in desired:
            continue
        group = stale.setdefault(replica.inference_service_id, [])
        if replica not in group:
            group.append(replica)
    return stale


async def _redeploy_service(
    database_session: AsyncSession,
    services,
    inference_service: DesiredInferenceServiceRow,
    replicas: list[DesiredInferenceServiceReplicaRow],
) -> list[uuid.UUID]:
    """Replace one service's renamed replicas; returns the inference nodes to tell."""
    from control_plane.inference_services import (
        _prepare_replicas,
        replica_requests_of,
        _record_deployment_plan,
        _remove_replicas,
        _write_replicas,
        service_env_file_ids,
        service_routing_columns,
    )

    prepared = await _prepare_replicas(
        database_session,
        services,
        model_catalog_id=inference_service.model_catalog_id,
        deploy_profile_path=inference_service.deploy_profile_path,
        replicas=await replica_requests_of(database_session, replicas),
        # A profile in no catalog is read from the service's own copy.
        deployed_inference_service=(
            inference_service if inference_service.model_catalog_id is None else None
        ),
        inference_service_env_file_ids=await service_env_file_ids(
            database_session, inference_service.inference_service_id
        ),
        leaving_inference_service_replica_ids=frozenset(
            replica.inference_service_replica_id for replica in replicas
        ),
    )
    # The service answers on what the new plan declares: its model name, its API
    # paths and the containers and ports that answer them, as a deploy sets them,
    # refused when another model name already holds one of its paths.
    routing_columns = await service_routing_columns(
        database_session,
        prepared.rendered[0][1],
        inference_service_id=inference_service.inference_service_id,
    )
    for column, value in routing_columns.items():
        setattr(inference_service, column, value)
    requested_at = datetime.now(UTC)
    await _remove_replicas(database_session, replicas, requested_at=requested_at)
    for _, plan, _ in prepared.rendered:
        await _record_deployment_plan(database_session, plan, requested_at)
    added_ids, _ = await _write_replicas(
        database_session,
        prepared,
        inference_service_id=inference_service.inference_service_id,
        requested_at=requested_at,
        requested_by_user_id=None,
    )
    inference_service.model_catalog_revision_id = prepared.loaded.reference.model_catalog_revision_id
    # The files the new replicas run, which a replica added later must run too.
    inference_service.deployed_profile_snapshot_digest = prepared.loaded.deployed_profile_snapshot_digest
    inference_service.deploy_profile_digest = prepared.loaded.reference.deploy_profile_digest
    replaced_ids = [replica.inference_service_replica_id for replica in replicas]
    affected = sorted({replica.inference_node_id for replica in replicas}, key=str)
    await record_audit(
        database_session,
        action="inference-service.redeploy-renamed-model-weights",
        trigger=_TRIGGER,
        actor=SystemActor(),
        client_ip=None,
        inference_node_id=affected[0] if len(affected) == 1 else None,
        routing_model_id=inference_service.routing_model_id,
        targets=[
            AuditTarget(kind="inference-service", id=inference_service.inference_service_id),
            *[
                AuditTarget(kind="inference-service-replica", id=replica_id)
                for replica_id in [*added_ids, *replaced_ids]
            ],
            *[AuditTarget(kind="inference-node", id=str(node_id)) for node_id in affected],
        ],
        parameters={
            "deploy_profile_path": inference_service.deploy_profile_path,
            "model_catalog_id": inference_service.model_catalog_id,
            "model_catalog_revision_id": inference_service.model_catalog_revision_id,
            "deployed_profile_snapshot_digest": inference_service.deployed_profile_snapshot_digest,
            "deploy_profile_digest": inference_service.deploy_profile_digest,
            "added_inference_service_replica_ids": added_ids,
            "removed_inference_service_replica_ids": replaced_ids,
            "warnings": prepared.warnings,
        },
        outcome="succeeded",
    )
    return affected


async def redeploy_replicas_with_renamed_model_weights(
    database_sessions: async_sessionmaker[AsyncSession],
    services,
    announce,
) -> None:
    """Replace every replica whose plan mounts a renamed model weight directory, one
    inference service per transaction; ``announce(inference_node_id)`` tells each
    affected node its new desired state. Each service is replaced under its own lock,
    and its stale replicas are read again under it, so instances that start together
    replace each service once. Self-guarding: a service that cannot be redeployed
    writes one error report and the rest still go."""
    async with database_sessions() as database_session:
        candidates = sorted(await _replicas_with_renamed_weights(database_session))
    for inference_service_id in candidates:
        async with database_sessions() as database_session:
            await advisory_transaction_lock(database_session, _LOCK_KEY_PREFIX + inference_service_id)
            replicas = (await _replicas_with_renamed_weights(database_session)).get(inference_service_id)
            if not replicas:
                continue
            inference_service = await database_session.get(
                DesiredInferenceServiceRow, inference_service_id
            )
            if inference_service is None:
                continue
            # Read before the attempt: a failed attempt rolls the session back and
            # expires the row, and its report still names the service.
            deploy_profile_path = inference_service.deploy_profile_path
            model_catalog_id = inference_service.model_catalog_id
            try:
                affected = await _redeploy_service(
                    database_session, services, inference_service, replicas
                )
                await database_session.commit()
            except Exception as exc:  # noqa: BLE001 -- converted to its report, below
                await database_session.rollback()
                detail = getattr(exc, "detail", None) or str(exc)
                message = (
                    f"Inference service {inference_service_id} (deploy profile "
                    f"{deploy_profile_path!r} of model catalog {model_catalog_id!r}) mounts model weights under a "
                    "name this release no longer uses, and could not be redeployed: "
                    f"{detail}. Its replicas stop once their inference nodes remove the "
                    "renamed weights. Fix the deploy profile in its catalog, then deploy "
                    "the model again."
                )
                logger.error("%s", message)
                await record_error_report(
                    domain="inference-services",
                    operation="upgrade: redeploy replicas with renamed model weights",
                    error=ErrorDetailView(
                        code=UPGRADE_REDEPLOY_FAILED_CODE,
                        message=message,
                        retryable=False,
                        context={"inference_service_id": inference_service_id},
                    ),
                    exception=exc,
                    involved_object_ids={"inference_service_id": inference_service_id},
                    request_capture=None,
                    authenticated_user_id=None,
                    client_ip=None,
                )
                continue
        logger.info(
            "Redeployed inference service %s: its replicas mounted model weights under a "
            "name this release no longer uses",
            inference_service_id,
        )
        for inference_node_id in affected:
            await announce(inference_node_id)
