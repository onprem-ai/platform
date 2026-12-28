"""The support text: one error report as Markdown that answers support's first question.

A customer who writes "I get an error" sends what they can copy. This text is what the page's
"Copy to Clipboard" copies, what ``error-reports/get`` answers as ``support_text`` and what
MCP returns: the same text everywhere, built here from the stored report on every read, never
stored (docs/architecture/error-reports.md).

It puts the answer first: the known error's headline and class, what failed and why, the
engine's own error line and log tail, what was deployed (pinned to its catalog revision), the
GPUs and neighbours at the failure, versions, then the package. It holds no ``Fix:`` line: it
states facts, and a step that is not certain helps nobody.

Every value was redacted where it was written (the inference node, and this plane at ingest).
Text is cropped, never refused, and a cropped part says so; ids are never shortened.
"""

import re
from typing import Literal

from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.build_version import UNREPORTED_BUILD_VERSION, installed_build_version
from control_plane.error_reports.domain import ErrorReportView, crop_log_text, crop_text
from control_plane.known_errors import (
    HOST_MEMORY_AT_FAILURE,
    PREVIOUS_BOOT_KERNEL_LINES,
    WAITING_REPLICAS,
    DOWNLOAD_SOURCE,
    DOWNLOAD_HTTP_RESPONSE,
    DOWNLOAD_PROGRESS,
    PROXY_IN_USE,
    DISK_SPACE,
    LATEST_CAUSE,
    IMAGE_PULL_PROGRESS,
    DOCKER_DISK_SPACE,
    REGISTRY_SIGN_IN,
    GPU_MEMORY_HOLDERS,
    CONTAINER_EVENTS,
    CONTAINER_STATE,
    LAST_STATUS,
    OUT_OF_MEMORY_KILL_LINES,
    ENGINE_COMMAND,
    ENGINE_ERROR_LINE,
    GPU_MEMORY_AT_FAILURE,
    IMAGE_REFERENCE,
    LOG_OUTPUT,
    OTHER_REPLICAS_ON_GPUS_AT_FAILURE,
    known_error,
)
from control_plane.models import DesiredInferenceServiceRow, ModelCatalogRow

# Context keys this plane writes when a report arrives.
DEPLOYED_PROFILE = "deployed_profile"
CONTROL_PLANE_RELEASE = "control_plane_release"
# The inference node writes this one on every report it sends.
INFERENCE_NODE_RELEASE = "inference_node_release"
# And this one on the report of an engine that ended: what its cause rests on.
CONCLUDED_FROM = "concluded_from"

SUPPORT_TEXT_MAX_CHARACTERS = 15000
MESSAGE_MAX_CHARACTERS = 1000
LOG_OUTPUT_MAX_CHARACTERS = 10000
STACK_TRACE_MAX_CHARACTERS = 3000
CONTEXT_VALUE_MAX_CHARACTERS = 2000
# Room the engine's log keeps for its newest lines while the evidence sections are fitted
# into SUPPORT_TEXT_MAX_CHARACTERS; it then gets all the room that is left.
LOG_RESERVE_CHARACTERS = 1500

# The evidence sections in the order they give up room when the text is over its limit:
# the least telling first. What failed, when and where, the versions, the package and the
# stack trace are never cropped as sections; their values are cropped one by one.
_CROPPED_FIRST = ("more", "node", "deployed", "download", "engine_rest", "engine_error_line")

_FENCE_LINE = re.compile(r"`{3,}")

# Context keys the text shows in their own section; every other key is listed under
# "More context", so nothing the report holds is left out.
_SECTION_KEYS = frozenset(
    {
        ENGINE_ERROR_LINE,
        LOG_OUTPUT,
        GPU_MEMORY_AT_FAILURE,
        OTHER_REPLICAS_ON_GPUS_AT_FAILURE,
        ENGINE_COMMAND,
        IMAGE_REFERENCE,
        DEPLOYED_PROFILE,
        CONTROL_PLANE_RELEASE,
        INFERENCE_NODE_RELEASE,
        WAITING_REPLICAS,
        DOWNLOAD_SOURCE,
        DOWNLOAD_HTTP_RESPONSE,
        DOWNLOAD_PROGRESS,
        PROXY_IN_USE,
        DISK_SPACE,
        LATEST_CAUSE,
        IMAGE_PULL_PROGRESS,
        DOCKER_DISK_SPACE,
        REGISTRY_SIGN_IN,
        GPU_MEMORY_HOLDERS,
        CONCLUDED_FROM,
        CONTAINER_EVENTS,
        CONTAINER_STATE,
        OUT_OF_MEMORY_KILL_LINES,
        LAST_STATUS,
        HOST_MEMORY_AT_FAILURE,
        PREVIOUS_BOOT_KERNEL_LINES,
    }
)


async def context_at_ingest(
    database_session: AsyncSession, involved_object_ids: dict[str, str]
) -> dict[str, str]:
    """What only this plane knows about a report arriving from an inference node, written
    into the report once: the deployed deploy profile pinned to its catalog revision (the
    service may be removed before anyone reads the report) and this plane's release."""
    context: dict[str, str] = {}
    release = installed_build_version()
    if release != UNREPORTED_BUILD_VERSION:
        context[CONTROL_PLANE_RELEASE] = release
    deployed = await deployed_profile_reference(
        database_session, involved_object_ids.get("inference_service_id")
    )
    if deployed is not None:
        context[DEPLOYED_PROFILE] = deployed
    return context


async def deployed_profile_reference(
    database_session: AsyncSession, inference_service_id: str | None
) -> str | None:
    """The deploy profile an inference service runs, pinned: catalog, repository,
    revision, path, whether the operator replaced files at deploy, and for a catalog on
    github.com the link to that revision's directory. None without the service."""
    # Imported here: catalog_sources reaches authentication, which records error reports
    # through this package, so a module-level import would be a cycle.
    from control_plane.catalog_sources import is_official_repository

    if not inference_service_id:
        return None
    service = await database_session.get(DesiredInferenceServiceRow, inference_service_id)
    if service is None:
        return None
    catalog = (
        await database_session.get(ModelCatalogRow, service.model_catalog_id)
        if service.model_catalog_id is not None
        else None
    )
    revision = service.model_catalog_revision_id
    path = service.deploy_profile_path
    if service.model_catalog_id is None:
        catalog_words = "no catalog (sent with the deploy)"
        repository = None
    elif catalog is None:
        catalog_words = f"catalog {service.model_catalog_id}, no longer registered"
        repository = None
    else:
        catalog_name = (
            "official catalog"
            if is_official_repository(catalog.source_location)
            else f"catalog {catalog.name or catalog.model_catalog_id}"
        )
        repository = catalog.source_location
        catalog_words = (
            f"{catalog_name} ({repository})" if repository else f"{catalog_name} (no upstream)"
        )
        if catalog.git_subdirectory:
            path = f"{catalog.git_subdirectory.strip('/')}/{path}"
    edited = service.deploy_profile_digest != service.deployed_profile_snapshot_digest
    lines = [
        f"{catalog_words}, revision {revision or 'not recorded'}, {path}, "
        + (
            "deployed with files replaced at deploy (the files that ran are in the package, "
            "deployment-plans/)"
            if edited
            else "deployed with the catalog's files unchanged"
        )
    ]
    if repository and revision and repository.startswith("https://github.com/"):
        lines.append(f"{repository.rstrip('/').removesuffix('.git')}/tree/{revision}/{path}")
    return "\n".join(lines)


def _fence(content: str) -> str:
    """A fenced block for ``content``, with a fence longer than any it contains."""
    fence = "```"
    while fence in content:
        fence += "`"
    return f"{fence}\n{content}\n{fence}"


def _what_failed(message: str) -> str:
    """The message without its ``Fix:`` steps: the first line, ``Cause:`` and the rest."""
    kept: list[str] = []
    in_fix = False
    for line in message.splitlines():
        stripped = line.strip()
        if stripped.startswith("Fix:"):
            in_fix = True
            continue
        if in_fix and (not stripped or stripped[0].isdigit()):
            continue
        in_fix = False
        kept.append(line)
    return "\n".join(kept).strip()


def context_labels(context: dict[str, str]) -> dict[str, str]:
    """A label for each context key this plane knows, naming what the value is and which
    process it came from; keys it does not know get none and are shown by their key."""
    container = context.get("container_name")
    of_container = f'container "{container}"' if container else "the engine's container"
    known: dict[str, str] = {
        LOG_OUTPUT: f"Log of {of_container} (stdout and stderr), the last lines before the failure",
        ENGINE_ERROR_LINE: f"Error line from the log of {of_container}",
        "matched_line": f"Line in the log of {of_container} that marked the failure",
        "container_name": "Container of the replica that failed",
        "exit_code": f"Exit code of {of_container}",
        ENGINE_COMMAND: "Engine command, per container",
        IMAGE_REFERENCE: "Engine image, per container",
        GPU_MEMORY_AT_FAILURE: "GPU memory used at the failure, per GPU",
        OTHER_REPLICAS_ON_GPUS_AT_FAILURE: "Other replicas on these GPUs at the failure",
        DEPLOYED_PROFILE: "Deploy profile that was deployed",
        CONTROL_PLANE_RELEASE: "Control plane release when the report arrived",
        INFERENCE_NODE_RELEASE: "Inference node release at the failure",
        "inference_service_replica_id": "Inference service replica",
        "inference_service_id": "Inference service",
        WAITING_REPLICAS: "Replicas waiting for this download",
        DOWNLOAD_SOURCE: "Where the failing request went",
        DOWNLOAD_HTTP_RESPONSE: "HTTP response of the failing request",
        DOWNLOAD_PROGRESS: "Download progress at the failure",
        PROXY_IN_USE: "Proxy in use",
        DISK_SPACE: "Disk space at the failure",
        LATEST_CAUSE: "Newest cause, when it differs from the first",
        IMAGE_PULL_PROGRESS: "Image pull progress at the failure",
        DOCKER_DISK_SPACE: "Free space on Docker's disk",
        REGISTRY_SIGN_IN: "Registry sign-in",
        GPU_MEMORY_HOLDERS: "Processes holding GPU memory at the failure",
        CONCLUDED_FROM: "What the cause was concluded from",
        CONTAINER_EVENTS: f"Docker's events for {of_container}",
        CONTAINER_STATE: f"Docker's state of {of_container}",
        "container_id": f"Id of {of_container}",
        OUT_OF_MEMORY_KILL_LINES: "Memory kills in the logs of the kernel and the out-of-memory daemons",
        LAST_STATUS: "Last status before the failure: what it was waiting for",
        HOST_MEMORY_AT_FAILURE: "Host RAM and swap at the failure, and each replica's share",
        PREVIOUS_BOOT_KERNEL_LINES: "The kernel's out-of-memory lines of the boot that ended",
        "previous_error_report_id": "Error report of the previous cause in this streak",
        "error_text": "Docker's complete error text",
        "docker_disk_space_not_measured": "Why Docker's free disk space was not measured",
        "proxy_in_use_not_read": "Why the proxy in use was not read",
        "running_replicas": "Replicas that were running when the connection was lost",
        "seconds_since_last_message": "Seconds since the node's last message",
        "connected_for_seconds": "Seconds the connection had lasted",
        "last_connection_phase": "Last connection status",
        "last_connection_error": "Last connection error",
        "session_end_reason": "How the connection ended",
        "phase_before_node_software_restart": "Replica phase before the node's software restarted",
        "engine_pid": "Engine process id",
    }
    return {key: known[key] for key in context if key in known}


def _crop_markdown(text: str, limit: int) -> tuple[str, bool]:
    """The text's beginning within ``limit`` characters, cut at a line end, and whether it
    was cropped. A cut inside a fenced block closes the block, so what follows is never
    read as code; the last line says how long the text was."""
    if len(text) <= limit:
        return text, False
    marker = f"[shortened: the first {{kept}} of {len(text)} characters]"
    longest_fence = max(
        (len(line) for line in text.splitlines() if _FENCE_LINE.fullmatch(line)), default=0
    )
    reserve = len(marker.format(kept=len(text))) + longest_fence + 2
    head = text[: max(0, limit - reserve)]
    head = head[: head.rfind("\n") + 1]
    open_fence: str | None = None
    for line in head.splitlines():
        if open_fence is None and _FENCE_LINE.fullmatch(line):
            open_fence = line
        elif open_fence is not None and line == open_fence:
            open_fence = None
    closing = f"{open_fence}\n" if open_fence is not None else ""
    return head + closing + marker.format(kept=len(head)), True


def _joined(pieces: list[str]) -> str:
    return "\n\n".join(piece for piece in pieces if piece) + "\n"


def build_support_text(
    report: ErrorReportView, stack_trace: str | None, stack_trace_absent_reason: str | None
) -> tuple[str, bool]:
    """The report's support text and whether any part of it was cropped.

    Every value is cropped on its own first. The text then fits its limit in this order:
    the short sections that say what failed, when and where, which versions and where the
    package is are kept whole; the evidence sections are cropped from the least telling
    up; the engine's log gets the room that is left, its newest lines first. No crop cuts
    inside a fenced block without closing it.
    """
    cropped = False
    context = dict(report.error.context)
    labels = context_labels(context)
    known = known_error(report.error.code)

    def value_of(key: str) -> str:
        nonlocal cropped
        value, was_cropped = crop_text(context[key], CONTEXT_VALUE_MAX_CHARACTERS)
        cropped |= was_cropped
        return value

    def as_list_value(key: str) -> str:
        """A value on a list line: its items and lines indented under it."""
        return value_of(key).replace("\n", "\n  ").replace("; ", "\n  ")

    header: list[str] = [f"# Error report {report.error_report_id}"]
    class_words: dict[Literal["expected", "unexpected"], str] = {
        "expected": "expected: an operator action or a wait resolves it",
        "unexpected": "unexpected: no operator action is known to fix it",
    }
    if known is not None:
        header.append(f"**{known.headline}** ({class_words[known.error_class]})")
    header.append(f"Code: `{report.error.code}`")

    message, was_cropped = crop_text(_what_failed(report.error.message), MESSAGE_MAX_CHARACTERS)
    cropped |= was_cropped
    what_failed = "## What failed\n\n" + message
    if context.get(CONCLUDED_FROM):
        what_failed += f"\n\n{labels[CONCLUDED_FROM]}:\n\n" + _fence(value_of(CONCLUDED_FROM))

    engine_error_line = ""
    if context.get(ENGINE_ERROR_LINE):
        engine_error_line = (
            labels[ENGINE_ERROR_LINE] + ":\n\n" + _fence(value_of(ENGINE_ERROR_LINE))
        )
    engine_rest: list[str] = []
    for key in (PREVIOUS_BOOT_KERNEL_LINES, OUT_OF_MEMORY_KILL_LINES, HOST_MEMORY_AT_FAILURE,
                CONTAINER_STATE, CONTAINER_EVENTS, LAST_STATUS, LATEST_CAUSE):
        if context.get(key):
            engine_rest.append(f"{labels[key]}:\n\n" + _fence(value_of(key)))
    log_text = context.get(LOG_OUTPUT) or ""
    has_engine_section = bool(engine_error_line or engine_rest or log_text)

    download: list[str] = []
    for key in (DOWNLOAD_SOURCE, DOWNLOAD_HTTP_RESPONSE, DOWNLOAD_PROGRESS, IMAGE_PULL_PROGRESS,
                REGISTRY_SIGN_IN, PROXY_IN_USE, DISK_SPACE, DOCKER_DISK_SPACE):
        if context.get(key):
            value = value_of(key)
            if "\n" in value:
                download.append(f"- {labels[key]}:\n\n" + _fence(value))
            else:
                download.append(f"- {labels[key]}: {value}")

    deployed: list[str] = []
    if context.get(DEPLOYED_PROFILE):
        deployed.append("- Deploy profile: " + value_of(DEPLOYED_PROFILE).replace("\n", "\n  "))
    for key in ("inference_service_id", "inference_service_replica_id"):
        if report.involved_object_ids.get(key):
            deployed.append(f"- {key}: {report.involved_object_ids[key]}")
    if context.get(IMAGE_REFERENCE):
        deployed.append("- Image: " + value_of(IMAGE_REFERENCE).replace("\n", "; "))
    if context.get(ENGINE_COMMAND):
        deployed.append("- Engine command:\n\n" + _fence(value_of(ENGINE_COMMAND)))
    if context.get(WAITING_REPLICAS):
        deployed.append(f"- {labels[WAITING_REPLICAS]}: " + as_list_value(WAITING_REPLICAS))

    node: list[str] = []
    if report.inference_node_id is not None:
        node.append(f"- Inference node: {report.inference_node_id}")
    if context.get(GPU_MEMORY_AT_FAILURE):
        node.append("- GPU memory at the failure: " + as_list_value(GPU_MEMORY_AT_FAILURE))
    if context.get(OTHER_REPLICAS_ON_GPUS_AT_FAILURE):
        node.append(
            "- Other replicas on these GPUs at the failure: "
            + as_list_value(OTHER_REPLICAS_ON_GPUS_AT_FAILURE)
        )
    if context.get(GPU_MEMORY_HOLDERS):
        node.append(f"- {labels[GPU_MEMORY_HOLDERS]}: " + as_list_value(GPU_MEMORY_HOLDERS))

    when = [
        f"- Occurred at: {report.occurred_at.isoformat()}",
        f"- Last occurred at: {report.last_occurred_at.isoformat()}",
        f"- Occurrences: {report.occurrence_count}",
        f"- Plane: {report.plane}",
        f"- Domain: {report.domain}",
        f"- Operation: {report.operation}",
        f"- Retryable: {'yes' if report.error.retryable else 'no'}",
    ]
    if report.correlation_id:
        when.append(f"- Correlation id: {report.correlation_id}")
    if report.exception_class_name:
        when.append(f"- Exception: {report.exception_class_name}")
    if report.source_file:
        when.append(
            f"- Source: {report.source_file}, {report.source_function}, line {report.source_line}"
        )

    versions = []
    if context.get(CONTROL_PLANE_RELEASE):
        versions.append(
            "- Control plane release (when the report arrived): "
            + value_of(CONTROL_PLANE_RELEASE)
        )
    if context.get(INFERENCE_NODE_RELEASE):
        versions.append(
            "- Inference node release (at the failure): " + value_of(INFERENCE_NODE_RELEASE)
        )

    more = []
    for key in sorted(context):
        if key in _SECTION_KEYS or not context[key]:
            continue
        value = value_of(key)
        if "\n" in value:
            more.append(f"- {labels.get(key, key)}:\n\n" + _fence(value))
        else:
            more.append(f"- {labels.get(key, key)}: {value}")
    for key in sorted(report.involved_object_ids):
        if key not in ("inference_service_id", "inference_service_replica_id"):
            more.append(f"- {key}: {report.involved_object_ids[key]}")

    state_reason = ""
    if report.package_state_reason:
        state_reason, was_cropped = crop_text(
            report.package_state_reason, CONTEXT_VALUE_MAX_CHARACTERS
        )
        cropped |= was_cropped
        state_reason = f" ({state_reason})"
    package_files, was_cropped = crop_text(
        "\n".join(
            f"- {file.path} ({file.byte_size} bytes): {file.description}"
            for file in report.package_files
        ),
        CONTEXT_VALUE_MAX_CHARACTERS,
    )
    cropped |= was_cropped
    package = "## Error report package\n\n" + "\n".join(
        line
        for line in (
            f"- Location: {report.package_location.value}",
            f"- State: {report.package_state.value}{state_reason}",
            f"- Size: {report.package_size_bytes} bytes",
            package_files,
        )
        if line
    )

    trace_section = ""
    if stack_trace:
        trace, was_cropped = crop_text(stack_trace, STACK_TRACE_MAX_CHARACTERS)
        cropped |= was_cropped
        trace_section = "## Stack trace\n\n" + _fence(trace)
    elif stack_trace_absent_reason:
        trace_section = "## Stack trace\n\n" + stack_trace_absent_reason

    # The pieces in the order they are read; the log goes in at "log".
    pieces: dict[str, str] = {
        "header": "\n\n".join(header),
        "what_failed": what_failed,
        "engine_heading": "## Engine error" if has_engine_section else "",
        "engine_error_line": engine_error_line,
        "log": "",
        "engine_rest": "\n\n".join(engine_rest),
        "download": "## Download\n\n" + "\n".join(download) if download else "",
        "deployed": "## Deployed\n\n" + "\n".join(deployed) if deployed else "",
        "node": "## Inference node\n\n" + "\n".join(node) if node else "",
        "when": "## When and where\n\n" + "\n".join(when),
        "versions": "## Versions\n\n" + "\n".join(versions) if versions else "",
        "more": "## More context\n\n" + "\n".join(more) if more else "",
        "package": package,
        "trace": trace_section,
    }
    log_label = labels.get(LOG_OUTPUT, LOG_OUTPUT) + ":\n\n"
    log_fence_overhead = len(_fence(log_text)) - len(log_text) if log_text else 0
    # Room held for the log's newest lines while the evidence sections are fitted.
    log_reserve = (
        len(log_label) + log_fence_overhead + 2 + min(len(log_text), LOG_RESERVE_CHARACTERS)
        if log_text
        else 0
    )
    for name in _CROPPED_FIRST:
        over = len(_joined(list(pieces.values()))) + log_reserve - SUPPORT_TEXT_MAX_CHARACTERS
        if over <= 0:
            break
        if pieces[name]:
            pieces[name], was_cropped = _crop_markdown(
                pieces[name], max(0, len(pieces[name]) - over)
            )
            cropped |= was_cropped
    if log_text:
        room = (
            SUPPORT_TEXT_MAX_CHARACTERS
            - len(_joined(list(pieces.values())))
            - len(log_label)
            - log_fence_overhead
            - 2
        )
        log, was_cropped = crop_log_text(log_text, max(0, min(LOG_OUTPUT_MAX_CHARACTERS, room)))
        cropped |= was_cropped
        pieces["log"] = log_label + _fence(log)

    text, was_cropped = _crop_markdown(
        "\n\n".join(piece for piece in pieces.values() if piece) + "\n",
        SUPPORT_TEXT_MAX_CHARACTERS,
    )
    return text, cropped or was_cropped
