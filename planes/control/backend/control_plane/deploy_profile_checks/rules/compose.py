"""Rules about the compose file: the subset, and everything a deploy needs of it.

These are the checks a deploy ran (and refused on) before the checker existed; they now
run at push, import, listing and deploy alike, as findings. A deploy is never refused
for them: the plan is rendered and sent, and the inference node's own validator
of the Compose subset -- its safety boundary -- says why a replica cannot start.
"""

from __future__ import annotations

import re

import yaml

from control_plane.ai_deploy_compose import (
    CONTAINER_FILES_DIRECTORY,
    CONTAINER_FILES_MOUNT_SOURCE,
    SECCOMP_FILTERS_URL,
    UNLIMITED_ULIMIT,
    deployment_plan_fields_in_profile,
    gpu_device_count_mismatches,
    ignored_compose_fields,
    seccomp_filter_problems,
    uses_container_files,
    service_problems,
)
from control_plane.ai_deploy_profiles import (
    ROUTING_MODEL_ID_VARIABLE,
    AiDeployProfileError,
    gateway_link_problems,
    compose_file_images,
)
from control_plane.deploy_profile_checks.profile_files import ProfileFiles, line_of
from control_plane.deploy_profile_checks.registry import (
    DeployContext,
    RuleNotApplicable,
    rule,
)
from control_plane.deploy_profile_checks.report import Problem, Severity
from control_plane.catalog import (
    MAX_CONTAINER_FILE_BYTES,
    MAX_PROFILE_CONTAINER_FILES_BYTES,
    container_file_oversize_message,
    container_files_total_message,
)

def _needs_compose(profile: ProfileFiles) -> None:
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if profile.compose_profile is None:
        raise RuleNotApplicable("the compose file did not parse")


def _problem(
    profile: ProfileFiles,
    rule_id: str,
    message: str,
    *,
    severity: Severity = Severity.ERROR,
    line_pattern: str | None = None,
    next_step: str | None = None,
) -> Problem:
    return Problem(
        rule_id=rule_id,
        severity=severity,
        file=profile.compose_path,
        line=line_of(profile.compose_text, line_pattern) if line_pattern else None,
        message=message,
        next_step=next_step,
    )


@rule("compose.subset", "The compose file stays inside the AI Deploy Compose subset")
def compose_in_subset(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if profile.compose_error is None:
        return []
    return [
        Problem(
            rule_id="compose.subset",
            severity=Severity.ERROR,
            file=profile.compose_path,
            line=None,
            message=profile.compose_error,
            next_step=None,
        )
    ]


@rule("compose.gpu-count", "The compose file reserves the GPUs the marker declares")
def gpu_count_agrees(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    _needs_compose(profile)
    gpu = profile.document.hardware.gpu  # type: ignore[union-attr]
    return [
        _problem(
            profile,
            "compose.gpu-count",
            f"the compose file and ai-deploy.yaml disagree on GPUs: {mismatch}",
            line_pattern=r"^\s*devices:",
        )
        for mismatch in gpu_device_count_mismatches(
            profile.compose_profile,  # type: ignore[arg-type]
            gpu.count if gpu is not None else 0,
        )
    ]


@rule("compose.plan-fields", "The compose file names nothing only a deployment plan may set")
def no_plan_fields(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    _needs_compose(profile)
    return [
        _problem(
            profile,
            "compose.plan-fields",
            f"the compose file names what only a deployment plan does: {field}",
        )
        for field in deployment_plan_fields_in_profile(profile.compose_profile)  # type: ignore[arg-type]
    ]


@rule("compose.images-pinned", "Every container image is pinned by digest")
def images_pinned(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A tag-only image deploys: each inference node resolves the tag at its first pull
    and pins what it got, so two nodes may run different images. A warning on a
    profile that is not stable; an error on a stable one, which pins every image."""
    if profile.compose_document is None:
        raise RuleNotApplicable("the compose file did not parse")
    try:
        images, image_errors = compose_file_images(
            profile.compose_document, profile.compose_path or "compose.yaml"
        )
    except AiDeployProfileError as error:
        return [_problem(profile, "compose.images-pinned", str(error))]
    problems = [
        _problem(profile, "compose.images-pinned", error, line_pattern=r"^\s*image:")
        for error in image_errors
    ]
    stable = profile.document is not None and profile.document.display.maturity == "stable"
    for image in images:
        if image.expected_digest is not None:
            continue
        problems.append(
            _problem(
                profile,
                "compose.images-pinned",
                (
                    f"the image {image.image_reference!r} has no digest. Each inference "
                    "node looks the tag up at its first pull and keeps the image it got, "
                    "so nodes deployed at different times may run different images"
                    + (
                        "; a stable profile pins every image"
                        if stable
                        else ""
                    )
                ),
                severity=Severity.ERROR if stable else Severity.WARNING,
                line_pattern=rf"^\s*image:\s*[\"']?{re.escape(image.image_reference)}",
                next_step="pin it as repository:tag@sha256:<digest>",
            )
        )
    return problems


@rule("api.gateway-upstreams", "Every API and engine event names a port its service exposes")
def gateway_upstreams_exposed(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """The marker's gateway upstreams (every API's and every engine event's container
    and port) against the compose file: the service exists and
    lists the port in 'expose', one port carries either requests or events, and the
    passthrough path prefixes fit the gateway."""
    _needs_compose(profile)
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    exposed = {
        service_name: {int(str(port)) for port in service.expose or [] if str(port).isdigit()}
        for service_name, service in profile.compose_profile.services.items()  # type: ignore[union-attr]
    }
    return [
        Problem(
            rule_id="api.gateway-upstreams",
            severity=Severity.ERROR,
            file=profile.marker_path,
            line=line_of(profile.marker_text, r"^\s*-?\s*container:"),
            message=message,
            next_step=None,
        )
        for message in gateway_link_problems(profile.document, exposed)
    ]


@rule("api.passthrough-path-variable", "A passthrough path_prefix names the routing model id")
def passthrough_path_names_the_model(
    profile: ProfileFiles, _context: DeployContext
) -> list[Problem]:
    """A passthrough path_prefix without {routing_model_id} is the same URL for every
    deployment of the profile, so only the first of them can hold it."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    passthroughs = profile.document.api.passthrough_apis()
    if not passthroughs:
        raise RuleNotApplicable("the profile has no passthrough API")
    return [
        Problem(
            rule_id="api.passthrough-path-variable",
            severity=Severity.WARNING,
            file=profile.marker_path,
            line=line_of(
                profile.marker_text,
                rf"^\s*-?\s*path_prefix:\s*{re.escape(passthrough.path_prefix)}\s*$",
            ),
            message=(
                f"the passthrough path_prefix {passthrough.path_prefix!r} does not name "
                "the routing model id, so every deployment of this profile asks for the "
                "same URL and only the first one gets it"
            ),
            next_step=f"start the path_prefix with /{ROUTING_MODEL_ID_VARIABLE}",
        )
        for passthrough in passthroughs
        if ROUTING_MODEL_ID_VARIABLE not in passthrough.path_prefix
    ]


@rule("compose.upstream-port-in-command", "Every gateway upstream port appears in its service's command")
def upstream_port_in_command(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A port written in two places can drift apart: the marker says 8080 while the
    engine serves on 8000. A hint, since an image may take its port from its own
    configuration."""
    _needs_compose(profile)
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    upstreams = [entry.api.gateway_upstream() for entry in profile.document.api.entries()] + [
        event.gateway_upstream() for event in profile.document.engine_events
    ]
    problems: list[Problem] = []
    seen: set[tuple[str, int]] = set()
    for upstream in upstreams:
        service = profile.compose_profile.services.get(upstream.container)  # type: ignore[union-attr]
        if service is None or (upstream.container, upstream.port) in seen:
            continue
        seen.add((upstream.container, upstream.port))
        command = " ".join(
            str(item) for item in [*(service.entrypoint or []), *(service.command or [])]
        )
        if not command or re.search(rf"(?<![0-9]){upstream.port}(?![0-9])", command):
            continue
        problems.append(
            _problem(
                profile,
                "compose.upstream-port-in-command",
                f"the marker names port {upstream.port} of {upstream.container!r}, which "
                "that service's command never mentions",
                severity=Severity.HINT,
                line_pattern=r"^\s*command:",
                next_step=(
                    "check that the engine listens on that port; if the image sets it "
                    "itself, nothing to change"
                ),
            )
        )
    return problems


#: The shells a command may start with: ``bash`` or ``sh``, with or without ``/bin/``.
_SHELLS = frozenset({"bash", "sh", "/bin/bash", "/bin/sh"})


@rule("compose.shell-in-command", "A shell that runs a script is the entrypoint, not the command")
def shell_in_command(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """Compose runs ``command`` as the arguments of the image's own entrypoint. On an
    image whose entrypoint is a program (vllm/vllm-openai's is ``vllm serve``), a command
    that starts with a shell hands the shell to that program as its arguments, and the
    container exits at start. A warning: on an image whose entrypoint is a shell, or
    that has none, the command runs as written."""
    _needs_compose(profile)
    problems: list[Problem] = []
    for service_name, service in profile.compose_profile.services.items():  # type: ignore[union-attr]
        command = service.command or []
        if service.entrypoint is not None or not command or command[0] not in _SHELLS:
            continue
        shell = command[0]
        problems.append(
            _problem(
                profile,
                "compose.shell-in-command",
                f"compose service {service_name!r} starts its command with {shell!r} and "
                "sets no entrypoint, so the command runs as arguments to the image's own "
                "entrypoint: on an image whose entrypoint is a program (for example "
                "vllm/vllm-openai's 'vllm serve'), that program receives the shell as its "
                "arguments and the container exits at start",
                severity=Severity.WARNING,
                line_pattern=rf"^\s*{re.escape(service_name)}:",
                next_step=(
                    f"move the shell to the entrypoint: 'entrypoint: [{shell}, -c]', and "
                    "keep only the script in 'command'"
                ),
            )
        )
    return problems


@rule("compose.services", "Every service can be run by an inference node")
def services_runnable(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """Container names, `$` variables, the health check, and every mount
    (``service_problems``, the same judgement a deployment plan's validation makes)."""
    _needs_compose(profile)
    compose = profile.compose_profile
    problems: list[Problem] = []
    for service_name, service in compose.services.items():  # type: ignore[union-attr]
        for message in service_problems(
            service_name, service, compose, f"compose service {service_name!r}"  # type: ignore[arg-type]
        ):
            problems.append(
                _problem(
                    profile,
                    "compose.services",
                    message,
                    line_pattern=rf"^\s*{re.escape(service_name)}:",
                )
            )
    return problems


@rule("compose.weights-roles", "Every weights volume binds a role the marker declares")
def weights_roles_declared(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    _needs_compose(profile)
    roles = set(profile.document.model.weights)  # type: ignore[union-attr]
    problems: list[Problem] = []
    for volume_name, declaration in sorted(
        (profile.compose_profile.volumes or {}).items()  # type: ignore[union-attr]
    ):
        extension = declaration.volume_extension
        if extension is None or extension.weights in roles:
            continue
        problems.append(
            _problem(
                profile,
                "compose.weights-roles",
                f"volume {volume_name!r} binds weights role {extension.weights!r}, which "
                "the profile's weights do not declare; the roles are "
                + ", ".join(sorted(roles)),
                line_pattern=rf"^\s*{re.escape(volume_name)}:",
            )
        )
    return problems


@rule(
    "compose.container-files",
    "Every file under container-files/ is small enough to send to the inference node",
)
def container_files_fit(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """When the compose file mounts ``./container-files`` or names a seccomp filter
    file in it, every file under the
    profile's ``container-files/`` is sent to the inference node, so each one, and all
    of them together, stay within what the control plane sends."""
    _needs_compose(profile)
    if not uses_container_files(profile.compose_profile):  # type: ignore[arg-type]
        raise RuleNotApplicable(
            f"the compose file neither mounts {CONTAINER_FILES_MOUNT_SOURCE} nor names a "
            "seccomp filter file in it, so no container files are sent"
        )
    prefix = f"{CONTAINER_FILES_DIRECTORY}/"
    problems: list[Problem] = []
    total = 0
    for path, content in sorted(profile.files.items()):
        if not path.startswith(prefix):
            continue
        total += len(content)
        if len(content) > MAX_CONTAINER_FILE_BYTES:
            problems.append(
                Problem(
                    rule_id="compose.container-files",
                    severity=Severity.ERROR,
                    file=path,
                    line=None,
                    message=container_file_oversize_message(path, len(content)),
                    next_step=None,
                )
            )
    if total > MAX_PROFILE_CONTAINER_FILES_BYTES:
        problems.append(
            _problem(profile, "compose.container-files", container_files_total_message(total))
        )
    return problems


def _key_line(text: str | None, location: tuple[str, ...]) -> int | None:
    """The 1-based line of the key at ``location`` in a YAML text, or None when the text
    or the key cannot be found (a rule's line is a pointer, never a refusal)."""
    if text is None:
        return None
    try:
        node = yaml.compose(text)
    except yaml.YAMLError:
        return None
    line: int | None = None
    for part in location:
        if not isinstance(node, yaml.MappingNode):
            return None
        match = next((pair for pair in node.value if pair[0].value == part), None)
        if match is None:
            return None
        key_node, node = match
        line = key_node.start_mark.line + 1
    return line


@rule("compose.ignored-fields", "The compose file carries no field the inference node ignores")
def ignored_fields(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A compose file may also run elsewhere, so the fields that change nothing on an
    inference node are accepted and left out of the deployment plan. Each is named, so
    an author does not expect it to work here."""
    if profile.compose_document is None:
        raise RuleNotApplicable("the compose file did not parse")
    return [
        Problem(
            rule_id="compose.ignored-fields",
            severity=Severity.HINT,
            file=profile.compose_path,
            line=_key_line(profile.compose_text, field.location),
            message=f"`{field.path}` is ignored: {field.reason}",
            next_step=(
                "nothing to do if the compose file also runs elsewhere; otherwise "
                f"remove `{field.key}`"
            ),
        )
        for field in ignored_compose_fields(profile.compose_document)
    ]


@rule(
    "compose.container-permissions",
    "No service asks for more than a replica container normally has",
)
def container_permissions(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A profile may run a container under a seccomp filter that allows the io_uring
    system calls, and set a locked-memory limit. Both are granted as asked; each is
    named here, so whoever deploys the profile sees that its container gets more than a
    replica container normally has, and what the inference node's machine must allow
    for it. A filter file an inference node would refuse is an error: the deploy is
    refused for it too."""
    compose = profile.compose_profile
    if compose is None:
        raise RuleNotApplicable("the compose file did not parse")
    problems: list[Problem] = [
        _problem(
            profile,
            "compose.container-permissions",
            message,
            line_pattern=r"^\s*security_opt:",
            next_step=(
                "ship the filter file under container-files/ as it is published: "
                f"{SECCOMP_FILTERS_URL}"
            ),
        )
        for message in seccomp_filter_problems(compose, profile.files)
    ]
    refused = bool(problems)
    for service_name, service in compose.services.items():
        if service.security_opt is not None and not refused:
            problems.append(
                _problem(
                    profile,
                    "compose.container-permissions",
                    f"service {service_name!r} runs under its own seccomp filter "
                    "(`security_opt`): its container may make the io_uring system calls, "
                    "which container engines refuse by default because kernel defects in "
                    "io_uring have been used to leave a container",
                    severity=Severity.HINT,
                    line_pattern=r"^\s*security_opt:",
                    next_step=(
                        "nothing to change if the engine needs io_uring; the inference "
                        "node's machine must allow it (kernel.io_uring_disabled = 0), and "
                        "the node says so at the start of the replica when it does not"
                    ),
                )
            )
        if service.ulimits is not None:
            limit = service.ulimits.memlock
            amount = "any amount of memory" if limit == UNLIMITED_ULIMIT else f"{limit} bytes of memory"
            problems.append(
                _problem(
                    profile,
                    "compose.container-permissions",
                    f"service {service_name!r} sets a locked-memory limit (`ulimits.memlock`): "
                    f"its container may lock {amount}, which the machine then cannot swap out",
                    severity=Severity.HINT,
                    line_pattern=r"^\s*memlock:",
                    next_step=(
                        "nothing to change if the engine needs it; locked memory counts "
                        "against deploy.resources.limits.memory when the service sets one"
                    ),
                )
            )
    return problems


__all__: list[str] = []
