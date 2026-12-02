"""A replica job's deployment plan: a compose file whose one service runs once.

A job runs the way a replica runs, from a deployment plan (``deployment_plans``): the
control plane renders it, stores it once in object storage and indexes it in the
``deployment_plans`` rows, and the inference node fetches its files with the file
transfer and verifies them before it runs anything. A job plan is format
``JOB_DEPLOYMENT_PLAN_FORMAT_VERSION``: its ``compose.yaml`` declares exactly one service,
with an image pinned by digest, and that service joins the replica's own network,
declared as an external network, so it reaches the replica's containers by their names.
A job that reads a cached file set is format ``JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION``:
the compose file declares one volume bound to the set (``x-ai-deploy.cached_file_set_path``),
which the service mounts read-only; the job's start lists the same set in
``cached_file_set_mounts``. A job without one stays format 6, so a node of an earlier
release keeps running it.
A plan is content-addressed, so the same job on the same replica is the same plan and is
neither stored nor fetched twice.
"""

import hashlib
from datetime import datetime
from typing import Any

import yaml
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.atomicity import insert_if_absent
from control_plane.deployment_plans import COMPOSE_PLAN_PATH, store_deployment_plan
from control_plane.document_object_store import DocumentObjectStore
from control_plane.models import DeploymentPlanFileRow, DeploymentPlanRow
from control_plane.tree_digest import tree_digest
from onprem_ai.platform.v1 import inference_management_pb2 as pb

#: The plan format of a job plan: the replica plans' compose subset, plus a service's
#: ``networks`` and a top-level external network named for the replica. An inference
#: node reports it in ``NodeCapabilities.supported_deployment_plan_format_versions``.
JOB_DEPLOYMENT_PLAN_FORMAT_VERSION = 6
#: The plan format of a job plan that mounts a cached file set read-only: format 6 plus
#: a top-level volume bound to the set and the service's read-only mount of it.
JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION = 7

#: The prefix of a replica's own network on its inference node; the replica id follows.
REPLICA_NETWORK_PREFIX = "onprem-ai-replica-"

#: The key the job's compose file declares the replica's network under.
_REPLICA_NETWORK_KEY = "replica"
#: The key the job's compose file declares its cached file set's volume under.
_CACHED_FILE_SET_VOLUME_KEY = "benchmark-files"


class ReplicaJobCachedFileSetMount(BaseModel):
    """One cached file set the job reads, and where its container sees it, read-only."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: ``<provider>/<cache_key>``, as the job's start lists it.
    cached_file_set_path: str
    #: An absolute path inside the job's container.
    container_path: str


class ReplicaJobService(BaseModel):
    """The job's one service, as its compose file writes it."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    name: str
    #: ``<repository>:<tag>@sha256:<hex>``.
    image: str
    command: tuple[str, ...]
    environment: dict[str, str] = {}
    #: The cached file set the job reads, mounted read-only; None for a job that reads none.
    cached_file_set_mount: ReplicaJobCachedFileSetMount | None = None


class RenderedReplicaJobPlan(BaseModel):
    """One rendered job plan: its files and its address."""

    model_config = ConfigDict(extra="forbid", strict=True)

    deployment_plan_digest: str
    files: dict[str, bytes]
    #: 6, or 7 for a plan that mounts a cached file set.
    deployment_plan_format_version: int = JOB_DEPLOYMENT_PLAN_FORMAT_VERSION

    def reference(self) -> pb.DeploymentPlanReference:
        """The plan as a job's start names it: digest, format, and every file's digest."""
        return pb.DeploymentPlanReference(
            deployment_plan_digest=self.deployment_plan_digest,
            deployment_plan_format_version=self.deployment_plan_format_version,
            files=[
                pb.DeploymentPlanFile(
                    relative_path=relative_path,
                    size_bytes=len(content),
                    sha256=hashlib.sha256(content).hexdigest(),
                )
                for relative_path, content in sorted(self.files.items())
            ],
        )


def render_replica_job_plan(inference_service_replica_id: str, service: ReplicaJobService) -> RenderedReplicaJobPlan:
    """The job plan of one service next to one replica. The same service next to the same
    replica renders the same bytes, so the same digest."""
    service_fields: dict[str, Any] = {"image": service.image, "command": list(service.command)}
    if service.environment:
        service_fields["environment"] = dict(sorted(service.environment.items()))
    service_fields["networks"] = {_REPLICA_NETWORK_KEY: {}}
    format_version = JOB_DEPLOYMENT_PLAN_FORMAT_VERSION
    compose: dict[str, Any] = {
        "services": {service.name: service_fields},
        "networks": {
            _REPLICA_NETWORK_KEY: {
                "external": True,
                "name": REPLICA_NETWORK_PREFIX + inference_service_replica_id,
            }
        },
    }
    if service.cached_file_set_mount is not None:
        format_version = JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION
        service_fields["volumes"] = [
            {
                "type": "volume",
                "source": _CACHED_FILE_SET_VOLUME_KEY,
                "target": service.cached_file_set_mount.container_path,
                "read_only": True,
            }
        ]
        compose["volumes"] = {
            _CACHED_FILE_SET_VOLUME_KEY: {
                "x-ai-deploy": {"cached_file_set_path": service.cached_file_set_mount.cached_file_set_path}
            }
        }
    files = {
        COMPOSE_PLAN_PATH: yaml.safe_dump(compose, sort_keys=False, allow_unicode=True, width=1 << 16).encode("utf-8")
    }
    return RenderedReplicaJobPlan(
        deployment_plan_digest=tree_digest(files), files=files, deployment_plan_format_version=format_version
    )


async def store_replica_job_plan(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    plan: RenderedReplicaJobPlan,
    stored_at: datetime,
) -> None:
    """Store the plan's files and index it once, exactly as a replica's plan is: a plan
    already stored is left as it is."""
    await store_deployment_plan(object_store, plan)
    created = await insert_if_absent(
        database_session,
        DeploymentPlanRow,
        {
            "deployment_plan_digest": plan.deployment_plan_digest,
            "deployment_plan_format_version": plan.deployment_plan_format_version,
            "stored_at": stored_at,
        },
    )
    if not created:
        return
    for plan_file in plan.reference().files:
        database_session.add(
            DeploymentPlanFileRow(
                deployment_plan_digest=plan.deployment_plan_digest,
                relative_path=plan_file.relative_path,
                size_bytes=plan_file.size_bytes,
                sha256=plan_file.sha256,
            )
        )
