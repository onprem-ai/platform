"""The AI Deploy Compose subset: what a profile's compose file may say, as strict
models, and the pieces the renderer reads out of it.

A profile's ``compose.yaml`` is not arbitrary Compose. ``deployment-rendering.md``
defines a strict, versioned subset: every accepted field has a defined meaning in
the inference-node replica contract, and anything outside the subset is refused with
the field that carried it -- never silently dropped. The permitted shape:

- ``services``: one or more, each with a digest-pinned ``image``, the
  ``entrypoint`` (replacing the image's own) and the ``command`` (its arguments) in
  list form, plain-string ``environment`` values, short-syntax ``volumes`` that
  bind declared named volumes or, read-only, the profile's ``container-files/``
  directory (``./container-files:<container path>:ro``), ``expose`` (internal ports; published host ports are
  the platform's, not the profile's), one ``healthcheck`` written as a CMD against
  a URL, ``shm_size``, one resource limit (``ulimits.memlock``, how much memory the
  container may lock), one security option (``security_opt`` naming a seccomp filter
  file among the profile's container files, which must be a filter the platform
  admits), ``deploy.resources`` reservations and limits (a GPU reservation as Compose's
  own ``devices`` entry), and the typed ``x-ai-deploy`` extensions (``role`` and the
  cross-service ``liveness`` coupling).
- ``volumes``: declared named volumes, each bound to a weights ``role`` through
  ``x-ai-deploy.weights``.
Ignored, so one compose file also runs elsewhere: fields that, dropped, change neither
what a container does nor what it may access (``IGNORED_FIELDS``: ``name``,
``version``, ``container_name``, ``restart``, ``labels``, ``logging``, ``ports``, the
default network, and ``x-`` fields other than ``x-ai-deploy``). A profile's compose
file is validated and rendered without them, and the checker names each one in a
hint (``compose.ignored-fields``). A deployment plan never carries them.

Refused on sight: ``build``, ``privileged``, every other ``security_opt`` value, host namespaces, every other bind
mount, ``depends_on`` (a replica's containers start together; ordering belongs inside
a command, as PaddleOCR-VL's wait loop does), any network other than the default,
external volumes, inline secrets, and every unknown field -- the strict models'
``extra="forbid"`` is the enforcement, and the refusal names the field. A field is
refused, not ignored, when running without it would change what a container does or
may access: a misspelled field is a setting lost, and a container that had more
access elsewhere would fail here with a reason far from its cause.

The renderer (``deployment_plans``) carries an accepted compose file into the
replica's deployment plan as authored, adding only what deploy decides: the chosen
GPUs' ``device_ids``, each weights volume's ``model_weight_directory``, and each
service's ``env_file`` list, the filenames of the env files attached at deploy. A
profile never names any of the three.
"""

import copy
import hashlib
import posixpath
import re
from collections.abc import Mapping
from typing import Any, Literal

import yaml

from control_plane.ai_deploy_schema import load_profile_yaml
from pydantic import BaseModel, ConfigDict, Field, TypeAdapter, field_validator, model_validator

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The profile's directory of files for its containers, relative to the profile
#: directory. A compose service mounts it with the one bind mount the subset accepts,
#: ``./container-files:<container path>:ro``; every file under it is then sent to the
#: inference node with the deployment plan.
CONTAINER_FILES_DIRECTORY = "container-files"
#: The host path of that bind mount, as the compose file writes it.
CONTAINER_FILES_MOUNT_SOURCE = f"./{CONTAINER_FILES_DIRECTORY}"

#: The renderer-provided variables: ``${AI_DEPLOY_ENDPOINT_<SERVICE>}`` becomes the
#: address a rendered target uses to reach that service. Compose's own ``$$``
#: escaping yields a literal ``$`` for the container's shell.
ENDPOINT_VARIABLE_PATTERN = re.compile(r"\$\{AI_DEPLOY_ENDPOINT_([A-Z0-9_]+)\}")
ESCAPED_DOLLAR_PATTERN = re.compile(r"\$\$")
#: A health check written as ``["CMD", "curl", "--fail", "http://.../health"]``: the
#: one form the subset accepts, because the node probes a URL.
HEALTH_URL_PATTERN = re.compile(r"^https?://[^/]+(:\d+)?(/.*)$")


class AiDeployComposeError(Exception):
    """A compose file is outside the subset, or cannot be rendered; the message is
    the complete reason, naming the service and the field."""


# --------------------------------------------------------------------------------------
# The fields a profile's compose file may carry and the inference node ignores
# --------------------------------------------------------------------------------------

#: The top-level fields ignored, with the reason an author reads in the checker's hint.
IGNORED_TOP_LEVEL_FIELDS: dict[str, str] = {
    "name": "the inference node names the project itself",
    "version": "Compose itself no longer reads it",
}
#: The service fields ignored, with the reason.
IGNORED_SERVICE_FIELDS: dict[str, str] = {
    "container_name": "the inference node names each container after its service",
    "restart": "the inference node restarts a container itself",
    "labels": "the inference node sets its own labels",
    "logging": "the inference node collects each container's output itself",
    "ports": (
        "the inference node publishes no port; clients reach the model through the "
        "API gateway, on the port that ai-deploy.yaml's api section names (the port "
        "must be in the service's expose list)"
    ),
}
_DEFAULT_NETWORK_REASON = "the services of a replica always share one network"
_EXTENSION_REASON = "an extension of another tool"
#: The one extension field the subset reads; every other ``x-`` field is ignored.
AI_DEPLOY_EXTENSION = "x-ai-deploy"


class IgnoredComposeField(BaseModel):
    """One field of a profile's compose file that the inference node ignores."""

    model_config = _STRICT

    #: The keys leading to it: ``("name",)``, ``("services", "engine", "ports")``.
    location: tuple[str, ...]
    #: Why dropping it changes nothing, in the author's terms.
    reason: str

    @property
    def key(self) -> str:
        """The field's own key, as the file spells it."""
        return self.location[-1]

    @property
    def path(self) -> str:
        """Where it is, as an author reads it: ``services.engine.ports``."""
        return ".".join(self.location)


def _is_default_network_only(networks: Any) -> bool:
    """A ``networks`` value naming only the default network, with no settings: every
    service is on it anyway. Anything else (another network, ``external``, aliases)
    changes what the containers reach, so it stays in and is refused."""
    if isinstance(networks, list):
        return networks == ["default"]
    if isinstance(networks, dict):
        return list(networks) == ["default"] and not networks["default"]
    return False


def _ignored_in(
    mapping: dict[str, Any], location: tuple[str, ...], reasons: dict[str, str]
) -> list[IgnoredComposeField]:
    """The ignored fields of one mapping: those ``reasons`` names, the default network
    alone, and every ``x-`` field but ``x-ai-deploy``, in file order."""
    ignored: list[IgnoredComposeField] = []
    for key, value in mapping.items():
        if not isinstance(key, str):
            continue
        if key in reasons:
            reason = reasons[key]
        elif key == "networks" and _is_default_network_only(value):
            reason = _DEFAULT_NETWORK_REASON
        elif key.startswith("x-") and key != AI_DEPLOY_EXTENSION:
            reason = _EXTENSION_REASON
        else:
            continue
        ignored.append(IgnoredComposeField(location=(*location, key), reason=reason))
    return ignored


def ignored_compose_fields(compose: dict[str, Any]) -> list[IgnoredComposeField]:
    """Every field of a profile's compose file the inference node ignores: the top
    level first, then each service, then each volume, each in file order."""
    ignored = _ignored_in(compose, (), IGNORED_TOP_LEVEL_FIELDS)
    for section, reasons in (("services", IGNORED_SERVICE_FIELDS), ("volumes", {})):
        entries = compose.get(section)
        if not isinstance(entries, dict):
            continue
        for entry_name, entry in entries.items():
            if isinstance(entry, dict):
                ignored += _ignored_in(entry, (section, str(entry_name)), reasons)
    return ignored


def without_ignored_compose_fields(compose: dict[str, Any]) -> dict[str, Any]:
    """The compose file as the inference node runs it: every ignored field dropped,
    everything else as written. Returns a copy; the argument is not changed."""
    stripped = copy.deepcopy(compose)
    for field in ignored_compose_fields(compose):
        target: Any = stripped
        for part in field.location[:-1]:
            target = target[part]
        del target[field.key]
    return stripped


# --------------------------------------------------------------------------------------
# The subset, as strict models
# --------------------------------------------------------------------------------------


class ComposeHealthCheck(BaseModel):
    """One service's health check. Only the CMD-against-a-URL form is accepted: the
    node probes a URL, and every other form would have to be translated into one."""

    model_config = _STRICT

    test: list[str] = Field(min_length=1)
    interval: str | None = None
    timeout: str | None = None
    retries: int | None = None
    start_period: str | None = None

    @field_validator("test")
    @classmethod
    def _validate_test_form(cls, value: list[str]) -> list[str]:
        if value[0] != "CMD":
            raise ValueError(
                f"the health check form {value[0]!r} is not in the subset: the "
                "inference node probes a URL, so write the check as "
                "['CMD', 'curl', '--fail', 'http://127.0.0.1:<port>/<path>']"
            )
        return value

    @model_validator(mode="after")
    def _validate_the_url(self) -> "ComposeHealthCheck":
        """The URL the check curls, checked where the profile is parsed.

        The URL's shape -- a plain http URL with an optional port and a path --
        is a property of the profile, not of any runtime, so it is refused at
        import (on the profile's index row, where the operator still has a
        cheap retry) instead of first at deploy, and the renderer's check at
        deploy behind it is defense in depth.
        """
        for argument in self.test:
            if "://" in argument:
                # Any scheme-carrying argument is the URL the check means: an
                # http(s) one is checked for its shape, anything else (ftp,
                # file) is the not-a-plain-http-URL refusal -- not the
                # no-URL-at-all one, so the message names what to change.
                if HEALTH_URL_PATTERN.match(argument) is None:
                    raise ValueError(
                        f"the health check curls {argument!r}, which is not a "
                        "plain http URL with an optional port and a path; write "
                        "it as ['CMD', 'curl', '--fail', "
                        "'http://127.0.0.1:<port>/<path>']"
                    )
                return self
        raise ValueError(
            "the health check curls no URL, so there is nothing for the "
            "inference node to probe; write it as "
            "['CMD', 'curl', '--fail', 'http://127.0.0.1:<port>/<path>']"
        )

    @property
    def url(self) -> str:
        """The URL the check curls; the one part the node reads."""
        for argument in self.test:
            if argument.startswith(("http://", "https://")):
                return argument
        raise AiDeployComposeError(
            "the health check curls no URL, so there is nothing for the inference "
            "node to probe; write it as "
            "['CMD', 'curl', '--fail', 'http://127.0.0.1:<port>/<path>']"
        )


class ComposeResourcePair(BaseModel):
    """The ``cpus``/``memory`` pair, checked where the profile is parsed: a
    size this control plane cannot convert (or a memory past what any
    container can be given) is a defect of the profile, named at import,
    not a refusal while a deploy is already underway."""

    model_config = _STRICT

    cpus: str | float | None = None
    memory: str | None = None

    @field_validator("cpus")
    @classmethod
    def _validate_cpus(cls, value: str | float | None) -> str | float | None:
        if value is not None:
            compose_cpus_millicores(value, "the deploy.resources cpus value")
        return value

    @field_validator("memory")
    @classmethod
    def _validate_memory(cls, value: str | None) -> str | None:
        if value is not None:
            compose_memory_bytes(value, "the deploy.resources memory value")
        return value


class ComposeDeviceRequest(BaseModel):
    """One ``deploy.resources.reservations.devices`` entry: GPUs, in Compose's own
    spelling, so a profile runs unchanged under plain Docker Compose.

    A profile asks generically with ``count``; a deployment plan names the GPUs it
    was placed on with ``device_ids``. Compose refuses both together, so exactly one
    is set. Every GPU-using service of a profile reserves the same count -- the
    profile's ``hardware.gpu.count`` -- and every one of them shares the replica's
    GPUs (``gpu_device_count_mismatches``).
    """

    model_config = _STRICT

    driver: Literal["nvidia"]
    count: int | None = Field(default=None, ge=1)
    device_ids: list[str] | None = Field(default=None, min_length=1)
    capabilities: list[Literal["gpu"]] = Field(min_length=1)

    @model_validator(mode="after")
    def _validate_count_or_device_ids(self) -> "ComposeDeviceRequest":
        if (self.count is None) == (self.device_ids is None):
            raise ValueError(
                "a GPU device reservation sets exactly one of 'count' (in a deploy "
                "profile) or 'device_ids' (in a deployment plan); Compose refuses "
                "both together"
            )
        return self


class ComposeResourceReservations(ComposeResourcePair):
    """``deploy.resources.reservations``: the cpus/memory pair plus GPU devices."""

    devices: list[ComposeDeviceRequest] | None = Field(
        default=None, min_length=1, max_length=1
    )


class ComposeDeployResources(BaseModel):
    """The ``deploy.resources`` block: reservations and limits, nothing else."""

    model_config = _STRICT

    reservations: ComposeResourceReservations | None = None
    limits: ComposeResourcePair | None = None


class ComposeDeploy(BaseModel):
    """The ``deploy`` block. Only ``resources`` is in the subset: replica count and
    placement are the platform's, not the profile's."""

    model_config = _STRICT

    resources: ComposeDeployResources | None = None


class ComposeLiveness(BaseModel):
    """A liveness check that may target another service of the group."""

    model_config = _STRICT

    service: str
    httpGet: dict[str, Any] = Field(min_length=1)

    @field_validator("httpGet")
    @classmethod
    def _validate_http_get(cls, value: dict[str, Any]) -> dict[str, Any]:
        if "port" not in value:
            raise ValueError("the liveness httpGet needs a port")
        return value


class ComposeServiceExtension(BaseModel):
    """The typed ``x-ai-deploy`` extension block of one service."""

    model_config = _STRICT

    liveness: ComposeLiveness | None = None


#: How a service names its container's seccomp filter, as Compose writes a file beside
#: the compose file: the one ``security_opt`` entry of the subset.
SECCOMP_FILTER_OPTION_PREFIX = f"seccomp={CONTAINER_FILES_MOUNT_SOURCE}/"

#: The seccomp filter files a replica container may run under, by SHA-256: each is one
#: release of Docker's default filter with one rule appended that allows the three
#: io_uring system calls, which the default refuses and an engine that reads tables
#: from disk with io_uring needs. A profile ships one of these files byte for byte. An
#: inference node admits exactly the same files, which it carries itself
#: (planes/inference/container-admission-control/iouringseccomp/filters); any other
#: file could open every call the default refuses, so it is never run.
ADMITTED_SECCOMP_FILTER_SHA256S = frozenset(
    {
        # docker-0.3.0-io-uring.json: github.com/moby/profiles seccomp v0.3.0 (Docker Engine 29).
        "c597f3d5cf32d0bca8dd5d728ceb1e279d3953be533e87db200554ad35b2b276",
    }
)

#: Where a profile's author copies an admitted filter file from.
SECCOMP_FILTERS_URL = "https://github.com/onprem-ai/deployment-catalog/tree/main/spec/seccomp"

#: "No limit" for a resource limit, as Compose writes it.
UNLIMITED_ULIMIT = -1
#: A resource limit is a signed 64-bit number on the inference node and in the kernel.
_LARGEST_ULIMIT = 1 << 63


class ComposeUlimits(BaseModel):
    """The ``ulimits`` block. One resource limit is in the subset: ``memlock``, how
    much memory the container may lock, as one whole number (``-1`` for no limit, or
    bytes). Compose's ``{soft, hard}`` form is refused: a soft limit below the hard one
    is a limit the engine inside would have to raise itself."""

    model_config = _STRICT

    memlock: int

    @field_validator("memlock")
    @classmethod
    def _validate_memlock(cls, value: int) -> int:
        if value != UNLIMITED_ULIMIT and not 0 < value < _LARGEST_ULIMIT:
            raise AiDeployComposeError(
                f"the ulimits memlock value is {value}, which is neither {UNLIMITED_ULIMIT} "
                f"(no limit) nor a number of bytes above 0 and below {_LARGEST_ULIMIT}"
            )
        return value


class ComposeService(BaseModel):
    model_config = _STRICT

    image: str
    # Compose semantics: ``entrypoint`` replaces the image's own entrypoint, and
    # ``command`` is its arguments; without ``entrypoint`` the image's own stays. The
    # list form only for both: a shell string would depend on a shell the image may
    # not have.
    entrypoint: list[str] | None = None
    command: list[str] | None = None
    environment: dict[str, str] | None = None
    # A deployment plan's field only: the filenames of the replica's pinned env files,
    # in attachment order (``deployment_plan_fields_in_profile`` refuses it in a
    # profile). Bare names in the plan directory; the node reads them as Compose does.
    env_file: list[str] | None = None
    volumes: list[str] | None = None
    expose: list[str | int] | None = None
    healthcheck: ComposeHealthCheck | None = None
    shm_size: str | int | None = None
    security_opt: list[str] | None = None
    ulimits: ComposeUlimits | None = None
    deploy: ComposeDeploy | None = None
    service_extension: ComposeServiceExtension | None = Field(
        default=None, alias="x-ai-deploy"
    )

    @field_validator("security_opt")
    @classmethod
    def _validate_security_opt(cls, value: list[str] | None) -> list[str] | None:
        """``security_opt`` is Compose's switch for all of a container's confinement,
        so one entry of one form is in the subset and every other is refused:
        ``seccomp=unconfined``, an apparmor or label option, a second entry, a file
        from outside the profile's container files."""
        if value is None:
            return value
        name = value[0].removeprefix(SECCOMP_FILTER_OPTION_PREFIX) if len(value) == 1 else ""
        is_filter_file = (
            len(value) == 1
            and value[0].startswith(SECCOMP_FILTER_OPTION_PREFIX)
            and name != ""
            and posixpath.normpath(name) == name
            and name != ".."
            and not name.startswith("../")
        )
        if not is_filter_file:
            raise AiDeployComposeError(
                f"security_opt is {value!r}; the one security option in the subset is a "
                "seccomp filter file among the profile's container files, written as one "
                f"entry '{SECCOMP_FILTER_OPTION_PREFIX}<file>'"
            )
        return value

    @field_validator("shm_size")
    @classmethod
    def _validate_shm_size(cls, value: str | int | None) -> str | int | None:
        """The container's ``/dev/shm``: the inference node applies the size as written,
        so a size it cannot read (or zero) is a defect of the profile, named at import,
        not a refusal while a deploy is already underway."""
        if value is not None and compose_memory_bytes(value, "the shm_size value") <= 0:
            raise AiDeployComposeError(
                f"the shm_size value is {value!r}, which is not a Compose memory size "
                "such as '8G' or '32gb' of more than 0"
            )
        return value


class ComposeVolumeExtension(BaseModel):
    """A declared volume's ``x-ai-deploy`` binding: the weights role it carries.

    ``weights`` names a weights role the marker declares. A deployment plan adds
    ``model_weight_directory``: the directory, relative to the inference node's
    weights root, the role resolved to at deploy. A deploy profile never names it
    (``deployment_plan_fields_in_profile``).
    """

    model_config = _STRICT

    weights: str
    model_weight_directory: str | None = Field(default=None, min_length=1)


class ComposeVolumeDeclaration(BaseModel):
    """A declared named volume, bound to one weights role."""

    model_config = _STRICT

    volume_extension: ComposeVolumeExtension | None = Field(
        default=None, alias="x-ai-deploy"
    )


class ComposeProfileDocument(BaseModel):
    """One compose file, validated against the subset."""

    model_config = _STRICT

    services: dict[str, ComposeService] = Field(min_length=1)
    volumes: dict[str, ComposeVolumeDeclaration] | None = None

    @model_validator(mode="after")
    def _validate_liveness_couplings(self) -> "ComposeProfileDocument":
        """Every liveness coupling must name a real other service on a port it serves.

        A coupling that targets a missing service, itself, or a port the target
        never declares would either fail at deploy time with a confusing probe
        error or silently mean nothing -- both are refused here, naming the
        declaring service, the target, and what to fix.
        """
        for service_name, service in self.services.items():
            extension = service.service_extension
            if extension is None or extension.liveness is None:
                continue
            liveness = extension.liveness
            target_name = liveness.service
            where = f"service {service_name!r} liveness"
            if target_name == service_name:
                raise ValueError(
                    f"{where} targets {target_name!r}, which is the declaring "
                    "service itself; a self-liveness is the service's own "
                    "healthcheck, not a coupling"
                )
            target = self.services.get(target_name)
            if target is None:
                raise ValueError(
                    f"{where} targets service {target_name!r}, which this compose "
                    f"file does not declare; the services are "
                    + ", ".join(repr(name) for name in sorted(self.services))
                )
            port = liveness.httpGet.get("port")
            served = set(exposed_ports(target))
            if target.healthcheck is not None:
                probe_port, _ = health_check_url_parts(
                    target, target_name, f"service {target_name!r} healthcheck"
                )
                served.add(probe_port)
            if port not in served:
                raise ValueError(
                    f"{where} probes port {port}, which service {target_name!r} "
                    "neither exposes nor healthchecks; the ports it serves are "
                    + ", ".join(str(p) for p in sorted(served))
                )
        return self


_PROFILE_ADAPTER: TypeAdapter[ComposeProfileDocument] = TypeAdapter(
    ComposeProfileDocument
)


def states_container_permission_fields(compose: ComposeProfileDocument) -> bool:
    """Whether any service states ``ulimits`` or ``security_opt``: the two fields only
    an inference node of deployment plan format 8 reads, so a plan that carries either
    is that format."""
    return any(
        service.ulimits is not None or service.security_opt is not None
        for service in compose.services.values()
    )


def parse_compose_profile(data: bytes, context: str) -> ComposeProfileDocument:
    """Parse and validate a deploy profile's compose file against the subset, without
    the fields the inference node ignores (``ignored_compose_fields``).

    Every refusal names the service and the field that caused it, so a contributor
    reading the error knows what to change.
    """
    compose = _validated(without_ignored_compose_fields(_compose_mapping(data, context)), context)
    _refuse_shared_memory_at_or_above_memory_limit(compose, context)
    return compose


def _refuse_shared_memory_at_or_above_memory_limit(
    compose: ComposeProfileDocument, context: str
) -> None:
    """A profile check, not a rule of the subset: ``/dev/shm`` is a tmpfs, and what is
    written to it counts against the container's memory limit, so a ``shm_size`` at or
    above ``deploy.resources.limits.memory`` gets the container killed for lack of memory
    once its shared memory fills, usually under load. Only the profile's own two values
    are compared: whether a replica's memory fits a machine is the host RAM booking's
    question. A deployment plan is rendered from a profile that passed this check, so
    the inference node's validator needs no copy of it."""
    for service_name, service in compose.services.items():
        if service.shm_size is None or service.deploy is None or service.deploy.resources is None:
            continue
        limits = service.deploy.resources.limits
        if limits is None or limits.memory is None:
            continue
        shm_bytes = compose_memory_bytes(service.shm_size, "the shm_size value")
        limit_bytes = compose_memory_bytes(limits.memory, "the deploy.resources memory value")
        if shm_bytes >= limit_bytes:
            raise AiDeployComposeError(
                f"{context}: service {service_name!r}: the shm_size value "
                f"{service.shm_size!r} is not smaller than the deploy.resources.limits.memory "
                f"value {limits.memory!r}: the container's /dev/shm counts against its memory "
                "limit, so it is killed for lack of memory once its shared memory fills; set "
                "shm_size below the memory limit"
            )


def parse_deployment_plan_compose(data: bytes, context: str) -> ComposeProfileDocument:
    """Parse and validate a deployment plan's compose file against the subset, as the
    inference node does. A plan is rendered without the ignored fields, so one that
    carries any of them is refused like any other field outside the subset -- except
    the top-level ``name``, which the node accepts and does not read: a control plane
    of the same major version may still send it."""
    compose = _compose_mapping(data, context)
    return _validated({key: value for key, value in compose.items() if key != "name"}, context)


def compose_document_mapping(data: bytes, context: str) -> dict[str, Any]:
    """A compose file's whole document as plain data, read by the same rules as the
    validation (a duplicated key is refused): the deployment plan renderer rewrites it
    so every field the profile states reaches the node as stated."""
    return _compose_mapping(data, context)


def _compose_mapping(data: bytes, context: str) -> dict[str, Any]:
    try:
        parsed = load_profile_yaml(data)
    except yaml.YAMLError as error:
        raise AiDeployComposeError(
            f"{context} is not valid YAML ({type(error).__name__}): {error}"
        ) from error
    if not isinstance(parsed, dict):
        raise AiDeployComposeError(
            f"{context} must be a YAML object, found {type(parsed).__name__}"
        )
    return parsed


def _validated(compose: dict[str, Any], context: str) -> ComposeProfileDocument:
    try:
        return _PROFILE_ADAPTER.validate_python(compose)
    except Exception as error:
        raise AiDeployComposeError(
            f"{context} is outside the AI Deploy Compose subset "
            f"({type(error).__name__}): {error}"
        ) from error


# --------------------------------------------------------------------------------------
# The pieces the renderer reads
# --------------------------------------------------------------------------------------


def service_volume_bindings(
    service: ComposeService, service_name: str, context: str
) -> list[tuple[str, str, bool]]:
    """One service's volumes as (source, container path, read-only) triples.

    Two short-syntax forms are in the subset: a *declared named volume*
    (``model:/models/model:ro``), and the profile's own ``container-files/``
    directory, read-only (``./container-files:/opt/profile-files:ro``), whose source
    is ``CONTAINER_FILES_MOUNT_SOURCE``. Every other path on the host -- an absolute
    path, ``~``, or another relative path -- is refused: where things live on the
    inference node is the node's to decide, never a profile's.
    """
    bindings: list[tuple[str, str, bool]] = []
    for entry in service.volumes or []:
        parts = str(entry).split(":")
        where = f"{context} service {service_name!r} volume {entry!r}"
        if len(parts) < 2:
            raise AiDeployComposeError(
                f"{where} is not in the subset's short form 'volume:/container/path[:ro]'"
            )
        source, container_path = parts[0], parts[1]
        read_only = len(parts) > 2 and parts[2] == "ro"
        if source == CONTAINER_FILES_MOUNT_SOURCE:
            if len(parts) != 3 or parts[2] != "ro":
                raise AiDeployComposeError(
                    f"{where} mounts {CONTAINER_FILES_MOUNT_SOURCE} without ':ro'; the "
                    "profile's container files are mounted read-only, so write it as "
                    f"'{CONTAINER_FILES_MOUNT_SOURCE}:<container path>:ro'"
                )
            if not container_path.startswith("/"):
                raise AiDeployComposeError(
                    f"{where} mounts {CONTAINER_FILES_MOUNT_SOURCE} at "
                    f"{container_path!r}; the container path must be absolute, such as "
                    "'/opt/profile-files'"
                )
        elif source.startswith(("/", "~", ".")) or source == "":
            raise AiDeployComposeError(
                f"{where} binds the host path {source!r}, which is not in the subset: "
                "the inference node decides where things live on it; bind a declared "
                "named volume, or put the files under the profile's "
                f"{CONTAINER_FILES_DIRECTORY}/ directory and mount it as "
                f"'{CONTAINER_FILES_MOUNT_SOURCE}:<container path>:ro'"
            )
        bindings.append((source, container_path, read_only))
    return bindings


def uses_container_files(compose: ComposeProfileDocument) -> bool:
    """Whether a service of the compose file mounts the profile's ``container-files/``
    directory or names a seccomp filter file in it: then every file under it is sent
    to the inference node."""
    return any(
        service.security_opt is not None
        or any(
            str(entry).split(":", 1)[0] == CONTAINER_FILES_MOUNT_SOURCE
            for entry in service.volumes or []
        )
        for service in compose.services.values()
    )


def seccomp_filter_path(service: ComposeService) -> str | None:
    """The seccomp filter file the service's ``security_opt`` names, as a path in the
    profile (``container-files/...``); None when it names none."""
    if service.security_opt is None:
        return None
    name = service.security_opt[0].removeprefix(SECCOMP_FILTER_OPTION_PREFIX)
    return f"{CONTAINER_FILES_DIRECTORY}/{name}"


def seccomp_filter_problems(
    compose: ComposeProfileDocument, profile_files: Mapping[str, bytes]
) -> list[str]:
    """Why an inference node would refuse a seccomp filter file the compose file names,
    one message per service: the file is not in the profile, or it is not an admitted
    filter byte for byte. The node makes the same judgement before it runs a container
    under the file; this says it before a deploy."""
    problems: list[str] = []
    for service_name, service in compose.services.items():
        path = seccomp_filter_path(service)
        if path is None:
            continue
        content = profile_files.get(path)
        if content is None:
            problems.append(
                f"compose service {service_name!r} names the seccomp filter ./{path}, "
                "which the profile does not have"
            )
        elif hashlib.sha256(content).hexdigest() not in ADMITTED_SECCOMP_FILTER_SHA256S:
            problems.append(
                f"compose service {service_name!r} names the seccomp filter ./{path}, "
                "which is not a filter an inference node admits. A replica runs under the "
                "container engine's default filter, or under that default with the "
                "io_uring system calls allowed beside it: copy that file unchanged from "
                f"{SECCOMP_FILTERS_URL} (any other filter, and a changed copy, is refused)"
            )
    return problems


def health_check_url_parts(
    service: ComposeService, service_name: str, context: str
) -> tuple[int, str]:
    """The (port, path) a service's health check probes."""
    if service.healthcheck is None:
        raise AiDeployComposeError(
            f"{context} service {service_name!r} declares no healthcheck; an "
            "inference node decides a replica is running from its own probe, so "
            "every service needs one"
        )
    match = HEALTH_URL_PATTERN.match(service.healthcheck.url)
    if match is None:
        raise AiDeployComposeError(
            f"{context} service {service_name!r} health check curls "
            f"{service.healthcheck.url!r}, which is not a plain http URL with an "
            "optional port and a path"
        )
    authority = service.healthcheck.url.split("/", 3)[2]
    port = int(authority.rsplit(":", 1)[1]) if ":" in authority else 80
    path = match.group(2) or "/"
    return port, path


def service_gpu_device_request(service: ComposeService) -> ComposeDeviceRequest | None:
    """The service's GPU device reservation, or ``None`` for a service without GPUs."""
    if (
        service.deploy is None
        or service.deploy.resources is None
        or service.deploy.resources.reservations is None
        or service.deploy.resources.reservations.devices is None
    ):
        return None
    return service.deploy.resources.reservations.devices[0]


def gpu_device_count_mismatches(
    compose: ComposeProfileDocument, gpu_count: int
) -> list[str]:
    """Every way a profile's compose file disagrees with its ``hardware.gpu.count``.

    ``gpu_count`` is the marker's count, ``0`` for a profile that declares no GPU.
    A GPU profile has at least one service reserving GPUs, and each one reserves
    exactly that count by ``count`` -- all of them share the replica's GPUs, as
    Compose gives them when the file runs standalone. A profile never names GPU
    UUIDs: those are the node's, written into the deployment plan at deploy.
    Returns one complete reason per mismatch, empty when the two agree.
    """
    mismatches: list[str] = []
    reserving = 0
    for service_name, service in compose.services.items():
        request = service_gpu_device_request(service)
        if request is None:
            continue
        reserving += 1
        where = f"service {service_name!r} deploy.resources.reservations.devices"
        if request.device_ids is not None:
            mismatches.append(
                f"{where} names device_ids, which a deploy profile never does: the "
                "GPUs are chosen at deploy; request them with 'count: "
                f"{gpu_count or 1}'"
            )
        elif gpu_count == 0:
            mismatches.append(
                f"{where} reserves {request.count} GPU(s), but the profile's "
                "ai-deploy.yaml declares no hardware.gpu; declare the GPU there or "
                "drop the reservation"
            )
        elif request.count != gpu_count:
            mismatches.append(
                f"{where} reserves {request.count} GPU(s), but the profile's "
                f"ai-deploy.yaml declares hardware.gpu.count {gpu_count}; the two "
                "must agree"
            )
    if gpu_count > 0 and reserving == 0:
        mismatches.append(
            f"the profile's ai-deploy.yaml declares hardware.gpu.count {gpu_count}, "
            "but no service reserves a GPU; add to each GPU service "
            "deploy.resources.reservations.devices: [{driver: nvidia, count: "
            f"{gpu_count}, capabilities: [gpu]}}]"
        )
    return mismatches


def deployment_plan_fields_in_profile(compose: ComposeProfileDocument) -> list[str]:
    """Every field a deployment plan writes at deploy that a deploy profile carries.

    GPU ``device_ids`` and a weights volume's ``model_weight_directory`` name what one
    inference node holds; a profile is placed on many, so it never names them. A
    service's ``env_file`` names the env files an operator attaches at deploy, which
    hold secrets a profile never carries. ``gpu_device_count_mismatches`` reports
    ``device_ids``; this reports the rest. Returns one complete reason per field, empty
    when the profile names none.
    """
    return [
        f"volume {volume_name!r} x-ai-deploy names model_weight_directory, which a "
        "deploy profile never does: the directory is resolved at deploy from the "
        "weights role; drop the field"
        for volume_name, declaration in sorted((compose.volumes or {}).items())
        if declaration.volume_extension is not None
        and declaration.volume_extension.model_weight_directory is not None
    ] + [
        f"service {service_name!r} names env_file, which a deploy profile never does: "
        "env files are attached when the model is deployed; drop the field"
        for service_name, service in sorted(compose.services.items())
        if service.env_file is not None
    ]


#: A container name the inference node accepts (its own rule).
SAFE_CONTAINER_NAME = re.compile(r"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")


def service_problems(
    service_name: str,
    service: ComposeService,
    compose: ComposeProfileDocument,
    context: str,
) -> list[str]:
    """Why an inference node cannot run one compose service, one complete reason
    each; empty when it can.

    The container name, every ``$`` variable in the entrypoint, command and
    environment, the health check, and every mount: a container path mounted once,
    and each volume either the profile's ``container-files`` or a declared volume
    with an ``x-ai-deploy`` weights binding. The one judgement of a service: the
    deploy profile checker reports these for a profile (``compose.services``), and a
    deployment plan's validation refuses on them.
    """
    problems: list[str] = []
    if SAFE_CONTAINER_NAME.match(service_name) is None:
        problems.append(
            f"{context} has a name that is not a safe container name; it must match "
            "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$, the rule inference nodes enforce"
        )
    try:
        for value in service.entrypoint or []:
            render_compose_value(str(value), f"{context} entrypoint")
        for value in service.command or []:
            render_compose_value(str(value), f"{context} command")
        for variable_value in (service.environment or {}).values():
            render_compose_value(str(variable_value), f"{context} environment")
        if service.healthcheck is not None:
            health_check_url_parts(service, service_name, context)
        bindings = service_volume_bindings(service, service_name, context)
    except AiDeployComposeError as error:
        problems.append(str(error))
        return problems
    seen_container_paths: dict[str, str] = {}
    for volume_name, container_path, _read_only in bindings:
        if container_path in seen_container_paths:
            problems.append(
                f"{context} mounts {container_path!r} twice "
                f"({seen_container_paths[container_path]!r} and {volume_name!r}); two "
                "volumes cannot share one container path"
            )
            continue
        seen_container_paths[container_path] = volume_name
        if volume_name == CONTAINER_FILES_MOUNT_SOURCE:
            continue
        declaration = (compose.volumes or {}).get(volume_name)
        if declaration is None or declaration.volume_extension is None:
            problems.append(
                f"{context} volume {volume_name!r} names no declared volume with an "
                "'x-ai-deploy' weights binding; bind one of the compose file's "
                "declared volumes"
            )
    return problems


def exposed_ports(service: ComposeService) -> list[int]:
    """The internal ports a service declares, in declaration order."""
    return [int(port) for port in (service.expose or [])]


def render_compose_value(value: str, context: str) -> str:
    """One compose string value as the container receives it.

    ``$$`` becomes the literal ``$`` for the container's own shell; any other
    ``$`` spelling is a Compose variable the renderer does not provide --
    refused by name rather than passed through broken. The check runs before
    the ``$$`` unescaping, so a shell variable the file spells ``$$VAR``
    (which the container must receive as ``$VAR``) is never mistaken for one.
    """
    _refuse_unknown_compose_variables(value, context)
    return ESCAPED_DOLLAR_PATTERN.sub("$", value)


def _refuse_unknown_compose_variables(text: str, context: str) -> None:
    """Every ``$`` in the file must be an escaped ``$$``; the renderer provides
    no variables, so any other ``$`` spelling would reach the container broken."""
    index = 0
    while True:
        position = text.find("$", index)
        if position == -1:
            return
        if position + 1 < len(text) and text[position + 1] == "$":
            index = position + 2
            continue
        spelled_out = text[position : position + 24].split(" ", 1)[0]
        raise AiDeployComposeError(
            f"{context} uses the Compose variable {spelled_out!r}, which the "
            "renderer does not provide: for a value the container's own shell "
            "expands, escape it as $$ in the compose file"
        )


#: The largest memory size the replica spec's field carries (int64): a
#: Compose value past it is a profile defect, named at import.
_MAXIMUM_MEMORY_BYTES = (1 << 63) - 1


def compose_memory_bytes(value: str | int, context: str) -> int:
    """A compose memory size in bytes: b, k, m, g, t are 1024-based, as Docker's own
    unit table defines them, and so are kb, mb, gb and tb."""
    if isinstance(value, int):
        return value
    text = str(value).strip()
    # Docker writes the units with and without the trailing b: 32g and 32gb.
    if len(text) >= 3 and text[-1].lower() == "b" and text[-2].lower() in "kmgt":
        text = text[:-1]
    multipliers = {
        "b": 1,
        "k": 1 << 10,
        "m": 1 << 20,
        "g": 1 << 30,
        "t": 1 << 40,
    }
    suffix = text[-1].lower()
    if suffix in multipliers:
        number = text[:-1]
    else:
        # A bare number is bytes in Compose.
        number, suffix = text, "b"
    try:
        if number != number.strip():
            # float() would accept "12 " but the inference node's parser does not: a size
            # this control plane accepts must be one the node reads.
            raise ValueError("a space between the number and the unit")
        bytes_value = int(float(number) * multipliers[suffix])
    except ValueError as error:
        raise AiDeployComposeError(
            f"{context} is {value!r}, which is not a Compose memory size such as "
            f"'8G' ({type(error).__name__}: {error})"
        ) from error
    if bytes_value > _MAXIMUM_MEMORY_BYTES:
        raise AiDeployComposeError(
            f"{context} is {value!r}, which is more memory than a container can "
            f"be given ({_MAXIMUM_MEMORY_BYTES} bytes, the largest size the "
            "replica spec carries); a profile asking for it would be refused "
            "when its deploy was already underway"
        )
    return bytes_value


def compose_cpus_millicores(value: str | float, context: str) -> int:
    """A compose cpu count in millicores: '0.5' or 2 becomes 500 or 2000."""
    try:
        return int(float(value) * 1000)
    except ValueError as error:
        raise AiDeployComposeError(
            f"{context} is {value!r}, which is not a Compose cpu count such as '2' "
            f"or 0.5 ({type(error).__name__}: {error})"
        ) from error
