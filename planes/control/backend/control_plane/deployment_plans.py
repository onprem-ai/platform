"""Deployment plans: what one inference service replica runs, rendered once, stored once.

A deployment plan is a directory of files, content-addressed by its tree digest
(``control_plane.tree_digest``):

=========================  ==========================================================
File                       Content
=========================  ==========================================================
``compose.yaml``           The profile's compose file, rendered: each GPU service's
                           ``count`` replaced by the chosen GPUs' ``device_ids``,
                           each weights volume's ``x-ai-deploy`` given the
                           ``model_weight_directory`` its role resolved to, every
                           service given the ``env_file`` list of the env files
                           attached at deploy, by filename, in attachment order, and
                           the engine's memory share written from the engine booking
                           and the chosen GPUs' memory (``engine_memory_share_of``).
``ai-deploy.yaml``         The profile's marker, verbatim.
``container-files/...``    Every file under the profile's ``container-files/``
                           directory, verbatim, at its profile-relative path, when
                           the compose file mounts that directory or names a seccomp
                           filter file in it; none otherwise.
=========================  ==========================================================

Rendering is a pure function of the loaded profile, the chosen GPUs with their memory
sizes and the attached env files' names, so the same inputs always produce the same
digest. An env file's
bytes are never in a plan: the plan names the file, and the replica's pinned env file
versions travel to the node inline in its desired state. The plan is written to the document object store
under ``deployment-plans/<deployment_plan_digest>/`` before any record names it, and the
inference node runs it as written: engine knowledge -- log-phase markers, phase time
limits, the health check cadence -- is the node's, never the plan's.

Rendering judges nothing: what is wrong with a profile is the deploy profile
checker's to say (``control_plane.deploy_profile_checks``), as findings shown before and
after the deploy, never as a refusal -- the operator is in the driver's seat. A plan is
rendered and stored whatever the checker found; when a finding was right, the inference
node's own validator of the Compose subset (its safety boundary) refuses the plan and
the replica says why. The one ``DeploymentPlanError`` left is a plan that cannot be
built at all: a weights role whose download has no directory to mount.
"""

import hashlib
import re
from typing import Any, Protocol

import yaml

from pydantic import BaseModel, ConfigDict

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.ai_deploy_compose import (
    AiDeployComposeError,
    ComposeProfileDocument,
    compose_document_mapping,
    ComposeService,
    parse_deployment_plan_compose,
    service_gpu_device_request,
    service_problems,
    states_container_permission_fields,
    without_ignored_compose_fields,
)
from control_plane.ai_deploy_profiles import (
    MODEL_ROUTED_API_FAMILIES,
    AiDeployGatewayUpstream,
    render_path_prefix,
    AiDeployProfileDocument,
    AiDeployProfileError,
    weights_sources_by_role,
)
from control_plane.gpu_memory_allocation import (
    engine_gpu_memory_fraction,
    engine_memory_share,
    write_engine_memory_share,
)
from control_plane.catalog import (
    CatalogModelImage,
    DeployProfileError,
    LoadedAiDeployProfile,
    catalog_model_image_from_reference,
)
from control_plane.document_object_store import DocumentObjectStore
from control_plane.model_weight_providers import ModelWeightSourceModel, model_weights_cache_key_for
from control_plane.tree_digest import tree_digest

#: The plan formats this renderer writes: the compose subset of ``compose.yaml`` and the
#: render-time fields it carries (``device_ids``, ``model_weight_directory``,
#: ``env_file``). An inference node reports the versions it runs
#: (``NodeCapabilities.supported_deployment_plan_format_versions``). Format 4 mounts the
#: profile's container files, the plan's ``container-files/``, with one read-only bind
#: mount, ``./container-files:<container path>:ro``, and names env files only as
#: ``<name>.env`` in ``env_file:`` lists. Format 5 adds env files with any filename and
#: mounted env files (``PinnedEnvFile.container_path``). Formats 6 and 7 are a job's plan
#: (``replica_jobs.plans``). Format 8 is format 5 and two fields of a service: a
#: locked-memory limit (``ulimits.memlock``) and a seccomp filter file among the plan's
#: container files (``security_opt``).
#:
#: A plan is rendered in the oldest format that can hold it: format 4 unless a pinned env
#: file needs format 5 or the profile's compose file needs format 8. So a node that runs
#: only format 4 keeps receiving every deploy it can run, and only a deploy that needs
#: what a newer format added asks for an update.
BASE_DEPLOYMENT_PLAN_FORMAT_VERSION = 4
ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION = 5
DEPLOYMENT_PLAN_FORMAT_VERSION = 8
DEPLOYMENT_PLANS_OBJECT_STORAGE_PREFIX = "deployment-plans/"
COMPOSE_PLAN_PATH = "compose.yaml"
MARKER_PLAN_PATH = "ai-deploy.yaml"

# The rule inference nodes enforce on a container name (DNS label rules); checked here
# too so a bad name is refused at deploy, not by the node.
#: What a plan's ``env_file`` entry may be: an env file's filename, a bare filename in
#: the plan directory; ``.`` and ``..`` match and are refused beside the pattern. The
#: inference node enforces the same rule.
ENV_FILE_NAME_AS_RENDERED_PATTERN = re.compile(r"^[A-Za-z0-9._-]{1,128}$")
#: The filenames a format 4 plan can name: ``<name>.env``.
_FORMAT_4_ENV_FILE_NAME_PATTERN = re.compile(r"^[a-z0-9_-]{1,64}\.env$")


class PlanEnvFile(BaseModel):
    """One env file a replica's plan is rendered with: its filename, and where it is
    mounted -- None for an env file the plan's ``env_file:`` lists name."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    env_file_name_as_rendered: str
    container_path: str | None = None


def deployment_plan_format_version_for(
    plan_env_files: tuple[PlanEnvFile, ...], compose_profile: ComposeProfileDocument
) -> int:
    """The oldest plan format that holds this compose file and these env files (see
    ``DEPLOYMENT_PLAN_FORMAT_VERSION``)."""
    if states_container_permission_fields(compose_profile):
        return DEPLOYMENT_PLAN_FORMAT_VERSION
    for plan_env_file in plan_env_files:
        if plan_env_file.container_path is not None:
            return ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION
        if _FORMAT_4_ENV_FILE_NAME_PATTERN.match(plan_env_file.env_file_name_as_rendered) is None:
            return ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION
    return BASE_DEPLOYMENT_PLAN_FORMAT_VERSION


def what_needs_deployment_plan_format(format_version: int, replica_label: str) -> str:
    """What of a replica's deploy needs a plan of this format, in an operator's words:
    what an inference node that does not run the format cannot run."""
    if format_version == DEPLOYMENT_PLAN_FORMAT_VERSION:
        return (
            f"the deploy profile of {replica_label}, whose compose file sets ulimits or "
            "security_opt (a locked-memory limit, or a seccomp filter that allows the "
            "io_uring system calls, for a container)"
        )
    return (
        f"the env files attached to {replica_label} (a mounted env file, or a filename "
        "that is not <name>.env)"
    )

_STRICT = ConfigDict(extra="forbid", strict=True)


class GatewayPathPrefix(BaseModel):
    """One passthrough API's path prefix on the API gateway, and what the container
    receives instead."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    path_prefix: str
    upstream_path_prefix: str
    # The container and port this path's requests go to.
    gateway_upstream: AiDeployGatewayUpstream


class DeploymentPlanError(Exception):
    """A deploy profile cannot be rendered on the chosen GPUs; the message says why."""


class EngineMemoryShareNotWrittenError(RuntimeError):
    """The rendered plan does not tell the engine the share the deploy wrote: a defect
    of the writer, never of the profile. Not a ``DeploymentPlanError``: no operator
    action fixes it, so the deploy answers 500 with an error report."""


class RenderedDeploymentPlan(BaseModel):
    """One rendered plan: its files, its address, and the index the records keep of it."""

    model_config = _STRICT

    deployment_plan_digest: str
    deployment_plan_format_version: int
    # Every file of the plan by its relative path, exactly the bytes the node runs.
    files: dict[str, bytes]
    # The name clients send as `model` and the '{routing_model_id}' in a passthrough
    # path_prefix: the profile's ``api.routing_model_id``.
    routing_model_id: str
    # The passthrough APIs' API gateway path prefixes, their variable filled in with the
    # routing model id, each beside the prefix the container receives in its place.
    gateway_path_prefixes: tuple[GatewayPathPrefix, ...]
    # The container and port of each API family routed by the request's ``model``
    # (``openai``, ``anthropic``) the profile serves.
    api_family_upstreams: dict[str, AiDeployGatewayUpstream]
    # The ports the engine publishes its event streams on (``engine_events``).
    byte_stream_upstreams: tuple[AiDeployGatewayUpstream, ...]
    # The chosen GPUs' UUIDs, sorted: what the plan's device_ids name.
    gpu_uuids: tuple[str, ...]
    # The weights the plan mounts, in the marker's order, and the directory each
    # resolved to (``<provider>/<model_weights_cache_key>``, relative to the weights root).
    model_weight_sources: tuple[ModelWeightSourceModel, ...]
    model_weight_directories: tuple[str, ...]
    # The distinct pinned images the plan's services run, in service order.
    model_images: tuple[CatalogModelImage, ...]
    # The replica's env files, in attachment order: the ones without a container path
    # are what every service's ``env_file`` lists.
    plan_env_files: tuple[PlanEnvFile, ...]
    # The VRAM the replica books on each of its GPUs: the profile's
    # ``hardware.gpu.memory_bytes_per_device``, 0 for a profile that declares no GPU.
    vram_allocated_bytes: int
    # The share of each GPU's memory the plan's engines are held to by their own memory
    # flag; None when no engine is held to one (``gpu_memory_allocation``).
    engine_gpu_memory_fraction: float | None
    # True when the deploy wrote that share from the engine booking; False when the plan
    # runs the share the profile wrote (an engine whose share the deploy does not write,
    # or a chosen GPU that reported no memory size).
    engine_memory_share_written: bool

    def reference(self) -> pb.DeploymentPlanReference:
        """The plan as a replica spec names it: digest, format, and every file's digest."""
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


def deployment_plan_prefix(deployment_plan_digest: str) -> str:
    """Where one plan's files live in the document object store."""
    return f"{DEPLOYMENT_PLANS_OBJECT_STORAGE_PREFIX}{deployment_plan_digest}/"


def deployment_plan_object_key(deployment_plan_digest: str, relative_path: str) -> str:
    """The object key of one file of one plan."""
    return deployment_plan_prefix(deployment_plan_digest) + relative_path


def model_weight_directory(source: ModelWeightSourceModel) -> str:
    """One model weight source's directory, relative to the node's weights root.

    The only place this name is built, so the plan's volumes and the replica's
    ``model_weight_directories`` can never disagree about which directory a source is.
    """
    return f"{source.provider}/{model_weights_cache_key_for(source)}"


def engine_memory_share_of(
    document: AiDeployProfileDocument,
    gpu_uuids: tuple[str, ...],
    total_vram_bytes_by_gpu_uuid: dict[str, int | None],
) -> float | None:
    """The share of each chosen GPU's memory that tells the engine its booking, or None.

    ``total_vram_bytes_by_gpu_uuid`` is each GPU's memory as the engine sees it: the
    total CUDA reports, which leaves out what the driver reserves for itself
    (``gpu_memory_allocation.engine_usable_vram_bytes_by_gpu_uuid``).

    The engine booking (``runtime.engine_memory_booking_bytes_per_device``), else the
    hardware booking (``hardware.gpu.memory_bytes_per_device``): the hardware booking
    covers what the engine takes beyond its budget under load, so the engine is told the
    smaller amount when the profile states it. One service takes one share, so on GPUs of
    different sizes it is the smallest GPU's: no GPU gets more than the booking. None for
    a profile without a GPU, and when a chosen GPU reported no memory size: the profile's
    own share then stays.
    """
    gpu = document.hardware.gpu
    if gpu is None or not gpu_uuids:
        return None
    totals = [total_vram_bytes_by_gpu_uuid.get(gpu_uuid) for gpu_uuid in gpu_uuids]
    if any(total is None or total <= 0 for total in totals):
        return None
    engine_booking = document.runtime.engine_memory_booking_bytes_per_device
    booking = engine_booking if engine_booking is not None else gpu.memory_bytes_per_device
    return engine_memory_share(booking, min(total for total in totals if total is not None))


def profile_model_images(
    compose_profile: ComposeProfileDocument, where: str
) -> list[CatalogModelImage]:
    """The distinct images the profile's services run, in service order: what a deploy
    requests on the node. Raises ``DeploymentPlanError`` naming a reference that is not
    an image.

    Every image is requested on the node: a pinned one by its digest, a tag-only one by
    its tag, which the node resolves at its first pull and pins. A reference that is not
    an image refuses the deploy with the reason: skipping it left the image out of the
    node's desired images, and the node then refused the replica blaming the control
    plane instead of the image name.
    """
    images: dict[str, CatalogModelImage] = {}
    for service in compose_profile.services.values():
        try:
            image = catalog_model_image_from_reference(str(service.image), f"{where} image")
        except DeployProfileError as error:
            raise DeploymentPlanError(f"{where} cannot be deployed: {error}") from error
        images.setdefault(image.model_image_id, image)
    return list(images.values())


def render_deployment_plan(
    loaded: LoadedAiDeployProfile,
    gpu_uuids: tuple[str, ...],
    plan_env_files: tuple[PlanEnvFile, ...],
    where: str,
    total_vram_bytes_by_gpu_uuid: dict[str, int | None],
) -> RenderedDeploymentPlan:
    """Render one deploy profile onto the chosen GPUs of one inference node.

    ``plan_env_files`` are the replica's attached env files, in attachment order; every
    service's ``env_file`` lists the ones without a container path, and a mounted one
    is refused when its container path is one the profile's own volumes mount. The
    mounts themselves are not written into the compose file: the inference node adds
    them from the pinned env files. ``where`` names the profile in every refusal
    ("Deploy profile 'x' of model catalog 'y'"). Synchronous and bounded -- the profile's files are at most a few MiB -- but it
    hashes every byte, so a caller on the event loop offloads it with ``asyncio.to_thread``.
    """
    document: AiDeployProfileDocument = loaded.document
    compose_profile: ComposeProfileDocument = loaded.compose_profile
    sorted_gpu_uuids = tuple(sorted(gpu_uuids))
    # The schema holds the routing model name to what the API gateway and the engine's
    # command line can carry.
    routing_model_id = document.api.routing_model_id
    try:
        sources_by_role = weights_sources_by_role(document)
    except AiDeployProfileError as error:
        raise DeploymentPlanError(f"{where} cannot be deployed: {error}") from error
    sources = list(sources_by_role.values())
    directory_by_role = _weight_directories_by_role(sources_by_role, where)
    images = profile_model_images(compose_profile, where)
    _refuse_a_mount_the_profile_holds(compose_profile, plan_env_files, where)
    share = engine_memory_share_of(document, sorted_gpu_uuids, total_vram_bytes_by_gpu_uuid)
    rendered_compose, share_written = _rendered_compose(
        loaded.compose_bytes,
        sorted_gpu_uuids,
        directory_by_role,
        _env_file_list(plan_env_files),
        share,
    )
    if share_written:
        _refuse_a_share_that_did_not_land(rendered_compose, share, where)
    model_weight_directories = tuple(model_weight_directory(source) for source in sources)
    files = {
        COMPOSE_PLAN_PATH: rendered_compose,
        MARKER_PLAN_PATH: loaded.marker_bytes,
        **loaded.container_files,
    }
    return RenderedDeploymentPlan(
        deployment_plan_digest=tree_digest(files),
        deployment_plan_format_version=deployment_plan_format_version_for(
            plan_env_files, compose_profile
        ),
        files=files,
        routing_model_id=routing_model_id,
        gateway_path_prefixes=tuple(
            GatewayPathPrefix(
                path_prefix=render_path_prefix(passthrough.path_prefix, routing_model_id),
                upstream_path_prefix=passthrough.upstream_path_prefix or "/",
                gateway_upstream=passthrough.gateway_upstream(),
            )
            for passthrough in document.api.passthrough_apis()
        ),
        api_family_upstreams={
            entry.kind: entry.api.gateway_upstream()
            for entry in document.api.entries()
            if entry.kind in MODEL_ROUTED_API_FAMILIES
        },
        byte_stream_upstreams=tuple(
            dict.fromkeys(event.gateway_upstream() for event in document.engine_events)
        ),
        gpu_uuids=sorted_gpu_uuids,
        model_weight_sources=tuple(sources),
        model_weight_directories=model_weight_directories,
        model_images=tuple(images),
        plan_env_files=plan_env_files,
        vram_allocated_bytes=(
            document.hardware.gpu.memory_bytes_per_device
            if document.hardware.gpu is not None
            else 0
        ),
        engine_gpu_memory_fraction=(
            share if share_written else engine_gpu_memory_fraction(compose_profile)
        ),
        engine_memory_share_written=share_written,
    )


class StorablePlan(Protocol):
    """What storing a plan reads: a replica's plan and a job's plan alike."""

    @property
    def deployment_plan_digest(self) -> str: ...

    @property
    def files(self) -> dict[str, bytes]: ...


async def store_deployment_plan(object_store: DocumentObjectStore, plan: StorablePlan) -> None:
    """Write a plan's files unless the store already holds every one of them.

    A plan is content-addressed, so a file already at its key with its size is the same
    file: redeploying the same profile on the same GPUs writes nothing, and two deploys
    racing to write one plan write identical bytes.
    """
    prefix = deployment_plan_prefix(plan.deployment_plan_digest)
    held_sizes = await object_store.list_keys_with_sizes(prefix)
    for relative_path, content in sorted(plan.files.items()):
        if held_sizes.get(relative_path) == len(content):
            continue
        await object_store.write_object(prefix + relative_path, content)


# -- the checks -------------------------------------------------------------------------


def _env_file_list(plan_env_files: tuple[PlanEnvFile, ...]) -> tuple[str, ...]:
    """The filenames every service's ``env_file`` lists: the env files not mounted."""
    return tuple(
        plan_env_file.env_file_name_as_rendered
        for plan_env_file in plan_env_files
        if plan_env_file.container_path is None
    )


def _refuse_a_mount_the_profile_holds(
    compose_profile: ComposeProfileDocument,
    plan_env_files: tuple[PlanEnvFile, ...],
    where: str,
) -> None:
    """Refuse a mounted env file at a container path one of the profile's volumes
    mounts, at or above it, or below it: one would hide the other in the container."""
    profile_paths: list[tuple[str, str]] = []
    for service_name, service in compose_profile.services.items():
        for entry in service.volumes or []:
            parts = str(entry).split(":")
            if len(parts) >= 2:
                profile_paths.append((service_name, parts[1].rstrip("/") or "/"))
    seen: dict[str, str] = {}
    for plan_env_file in plan_env_files:
        container_path = plan_env_file.container_path
        if container_path is None:
            continue
        name = plan_env_file.env_file_name_as_rendered
        if container_path in seen:
            raise DeploymentPlanError(
                f"Env files {seen[container_path]!r} and {name!r} are both mounted at "
                f"{container_path!r}. Choose a different container path for one of them."
            )
        seen[container_path] = name
        for service_name, profile_path in profile_paths:
            if _paths_overlap(container_path, profile_path):
                raise DeploymentPlanError(
                    f"Env file {name!r} cannot be mounted at {container_path!r}: "
                    f"{where} already mounts {profile_path!r} in its service "
                    f"{service_name!r}, and one would hide the other. Choose a container "
                    "path outside the profile's own mounts."
                )


def _paths_overlap(first: str, second: str) -> bool:
    """Whether one absolute path is the other, or lies inside it."""
    first, second = first.rstrip("/") or "/", second.rstrip("/") or "/"
    return (
        first == second
        or first.startswith(second.rstrip("/") + "/")
        or second.startswith(first.rstrip("/") + "/")
    )


def _weight_directories_by_role(
    sources_by_role: dict[str, ModelWeightSourceModel], where: str
) -> dict[str, str]:
    """The node directory of each weights download, by the role a compose volume binds
    it by (the marker keys its weights by role)."""
    directory_by_role: dict[str, str] = {}
    for role, source in sources_by_role.items():
        try:
            directory_by_role[role] = model_weight_directory(source)
        except ValueError as error:
            raise DeploymentPlanError(
                f"{where} weights role {role!r} cannot be deployed: {error}"
            ) from error
    return directory_by_role


def _check_service(
    where: str,
    service_name: str,
    service: ComposeService,
    compose_profile: ComposeProfileDocument,
) -> None:
    """Refuse a plan's service an inference node cannot run, with the first reason
    ``service_problems`` gives -- the judgement the deploy profile checker reports for
    a profile (``compose.services``)."""
    context = f"{where} compose service {service_name!r}"
    try:
        catalog_model_image_from_reference(str(service.image), f"{context} image")
    except DeployProfileError as error:
        # A tag-only image is a reference too: the node resolves it. Only what
        # is not an image reference at all is refused here.
        raise DeploymentPlanError(f"{context} cannot be deployed: {error}") from error
    problems = service_problems(service_name, service, compose_profile, context)
    if problems:
        raise DeploymentPlanError(problems[0])


# -- the plan, as the node reads it -------------------------------------------------------


def validate_deployment_plan_compose(
    compose_bytes: bytes,
    gpu_uuids: tuple[str, ...],
    model_weight_directories: tuple[str, ...],
    env_file_names_as_rendered: tuple[str, ...],
    where: str,
) -> ComposeProfileDocument:
    """Refuse a plan's compose file that the inference node would refuse to run.

    The control plane's half of the shared Compose subset conformance
    (``contracts/deployment-plans/compose-subset-conformance.yaml``): it keeps this
    validator and the node's in agreement. A deploy does not call it -- nothing the
    control plane finds blocks a deploy; the node's own copy decides what runs.

    The same subset the node's validator enforces, for the replica the plan is
    rendered for: every GPU request names exactly ``gpu_uuids`` by ``device_ids``,
    every weights volume names a ``model_weight_directory`` among
    ``model_weight_directories``, every ``env_file`` entry is a bare filename among
    ``env_file_names_as_rendered`` (the replica's pinned env files that are not mounted),
    and no service carries an ``x-ai-deploy`` key outside the subset. The
    shared conformance corpus (``contracts/deployment-plans/``) pins that both
    validators agree. Every refusal is a ``DeploymentPlanError`` naming the service or
    field.
    """
    try:
        compose = parse_deployment_plan_compose(
            compose_bytes, f"{where} deployment plan compose.yaml"
        )
    except AiDeployComposeError as error:
        raise DeploymentPlanError(str(error)) from error
    placed = sorted(gpu_uuids)
    for service_name, service in compose.services.items():
        _check_service(where, service_name, service, compose)
        _check_env_file_names(where, service_name, service, env_file_names_as_rendered)
        request = service_gpu_device_request(service)
        if request is None:
            continue
        context = f"{where} compose service {service_name!r} deploy.resources.reservations.devices"
        if request.device_ids is None:
            raise DeploymentPlanError(
                f"{context} asks for GPUs by count; a deployment plan names the "
                "replica's GPUs by device_ids"
            )
        if sorted(request.device_ids) != placed:
            raise DeploymentPlanError(
                f"{context} names the GPUs {sorted(request.device_ids)}, but the replica "
                f"was placed on {placed}"
            )
    for volume_name, declaration in sorted((compose.volumes or {}).items()):
        extension = declaration.volume_extension
        if extension is None:
            continue
        directory = extension.model_weight_directory
        if directory is None:
            raise DeploymentPlanError(
                f"{where} volume {volume_name!r} binds weights role {extension.weights!r} "
                "but names no model_weight_directory; rendering resolves every weights "
                "role"
            )
        if directory not in model_weight_directories:
            raise DeploymentPlanError(
                f"{where} volume {volume_name!r} mounts the model weight directory "
                f"{directory!r}, which is not in the replica's model weight directories "
                f"{sorted(model_weight_directories)}"
            )
    return compose


def _check_env_file_names(
    where: str,
    service_name: str,
    service: ComposeService,
    env_file_names_as_rendered: tuple[str, ...],
) -> None:
    """A service's ``env_file`` names only the replica's pinned env files, as bare
    filenames in the plan directory: no path, nothing the replica does not pin."""
    context = f"{where} compose service {service_name!r} env_file"
    seen_names: set[str] = set()
    for env_file_name in service.env_file or []:
        if (
            ENV_FILE_NAME_AS_RENDERED_PATTERN.match(env_file_name) is None
            or env_file_name in {".", ".."}
        ):
            raise DeploymentPlanError(
                f"{context} names {env_file_name!r}, which is not an env file's filename: "
                "an entry is one filename of 1 to 128 of A-Z, a-z, 0-9, '.', '_' and '-', "
                "in the plan directory, with no path, and never '.' or '..'"
            )
        if env_file_name not in env_file_names_as_rendered:
            raise DeploymentPlanError(
                f"{context} names {env_file_name!r}, which is not among the replica's "
                f"pinned env files {list(env_file_names_as_rendered)}"
            )
        if env_file_name in seen_names:
            raise DeploymentPlanError(f"{context} names {env_file_name!r} twice")
        seen_names.add(env_file_name)


# -- the compose file ---------------------------------------------------------------------


def _refuse_a_share_that_did_not_land(
    rendered_compose: bytes, share: float | None, where: str
) -> None:
    """Read the written share back from the rendered compose file, as the checker reads
    a profile: any spelling the writer missed or broke shows as another value, and the
    engine is never started with an amount nobody chose."""
    reread = engine_gpu_memory_fraction(
        parse_deployment_plan_compose(rendered_compose, f"{where}, rendered")
    )
    if share is None or reread is None or abs(reread - share) > 1e-9:
        raise EngineMemoryShareNotWrittenError(
            f"{where}: the deploy wrote the engine's GPU memory share {share} into the "
            f"plan, but the plan reads {reread}. The plan was not stored and nothing was "
            "started."
        )


def _rendered_compose(
    compose_bytes: bytes,
    gpu_uuids: tuple[str, ...],
    directory_by_role: dict[str, str],
    env_file_names_as_rendered: tuple[str, ...],
    engine_memory_share: float | None,
) -> tuple[bytes, bool]:
    """The profile's compose file with the GPUs, weight directories, env file names and
    the engine's memory share written in, and the fields the inference node ignores left
    out; beside it, whether the share was written.

    Rewritten from the file's own parse rather than from the subset models, so every
    other field the profile states reaches the node as the profile stated it. Comments
    do not survive; the profile at its catalog revision keeps them.
    """
    compose: dict[str, Any] = without_ignored_compose_fields(
        compose_document_mapping(compose_bytes, "the deploy profile's compose file")
    )
    for service in compose["services"].values():
        if env_file_names_as_rendered:
            # Every service of the replica runs with the same env files: they configure
            # the replica, and a sidecar reads the same secrets its engine does.
            service["env_file"] = list(env_file_names_as_rendered)
        reservations = ((service.get("deploy") or {}).get("resources") or {}).get(
            "reservations"
        ) or {}
        if not gpu_uuids:
            # Compose reads a device request without `count` or `device_ids` as every
            # GPU on the host, so no GPU selected means no device request at all.
            reservations.pop("devices", None)
            continue
        for device_request in reservations.get("devices") or []:
            # Compose refuses `count` and `device_ids` together: the operator's
            # selection replaces the profile's count, whatever its size.
            device_request.pop("count", None)
            device_request["device_ids"] = list(gpu_uuids)
    for volume in (compose.get("volumes") or {}).values():
        extension = (volume or {}).get("x-ai-deploy") or {}
        role = extension.get("weights")
        if role is not None:
            extension["model_weight_directory"] = directory_by_role[role]
    share_written = engine_memory_share is not None and write_engine_memory_share(
        compose, engine_memory_share
    )
    return yaml.dump(
        compose,
        Dumper=_PlanDumper,
        sort_keys=False,
        allow_unicode=True,
        default_flow_style=False,
        width=1 << 16,
    ).encode("utf-8"), share_written


class _PlanDumper(yaml.SafeDumper):
    """A safe dumper that writes multi-line strings as literal blocks, as profiles do."""


def _represent_string(dumper: yaml.SafeDumper, value: str) -> yaml.Node:
    style = "|" if "\n" in value else None
    return dumper.represent_scalar("tag:yaml.org,2002:str", value, style=style)


_PlanDumper.add_representer(str, _represent_string)


__all__ = [
    "BASE_DEPLOYMENT_PLAN_FORMAT_VERSION",
    "COMPOSE_PLAN_PATH",
    "DEPLOYMENT_PLANS_OBJECT_STORAGE_PREFIX",
    "DEPLOYMENT_PLAN_FORMAT_VERSION",
    "ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION",
    "ENV_FILE_NAME_AS_RENDERED_PATTERN",
    "MARKER_PLAN_PATH",
    "DeploymentPlanError",
    "EngineMemoryShareNotWrittenError",
    "PlanEnvFile",
    "RenderedDeploymentPlan",
    "deployment_plan_format_version_for",
    "what_needs_deployment_plan_format",
    "deployment_plan_object_key",
    "deployment_plan_prefix",
    "engine_memory_share_of",
    "model_weight_directory",
    "render_deployment_plan",
    "store_deployment_plan",
]
