"""The control plane's copy of the known errors (contracts/error-codes/known-errors.yaml).

Every failure code an inference service replica can report, with its headline (the few
bold words the UI shows), its class (expected: an operator action or a wait resolves it;
unexpected: no operator action is known to fix it) and the evidence keys its error report
carries. The inference node reads the same file; ``contracts/gen/generate.sh known-errors`` writes both copies, and a
test fails when this copy differs from the contract.

The file is part of this package, read once at import: it is built in, so a copy that does
not parse stops the control plane at start, and a test catches that first.
"""

from functools import cache
from pathlib import Path
from typing import Literal

import yaml
from pydantic import BaseModel, ConfigDict, Field

KNOWN_ERRORS_PATH = Path(__file__).with_name("known_errors.yaml")

_STRICT = ConfigDict(extra="forbid", strict=True)

# The evidence keys an entry may name: keys of an error report's context, filled by the
# inference node at the failure. The contract file says what each holds.
ENGINE_ERROR_LINE = "engine_error_line"
LOG_OUTPUT = "log_output"
GPU_MEMORY_AT_FAILURE = "gpu_memory_at_failure"
OTHER_REPLICAS_ON_GPUS_AT_FAILURE = "other_replicas_on_gpus_at_failure"
ENGINE_COMMAND = "engine_command"
IMAGE_REFERENCE = "image_reference"
WAITING_REPLICAS = "waiting_replicas"
DOWNLOAD_SOURCE = "download_source"
DOWNLOAD_HTTP_RESPONSE = "download_http_response"
DOWNLOAD_PROGRESS = "download_progress"
PROXY_IN_USE = "proxy_in_use"
DISK_SPACE = "disk_space"
LATEST_CAUSE = "latest_cause"
IMAGE_PULL_PROGRESS = "image_pull_progress"
DOCKER_DISK_SPACE = "docker_disk_space"
REGISTRY_SIGN_IN = "registry_sign_in"
GPU_MEMORY_HOLDERS = "gpu_memory_holders"
CONTAINER_STATE = "container_state"
CONTAINER_EVENTS = "container_events"
LAST_STATUS = "last_status"
HOST_MEMORY_AT_FAILURE = "host_memory_at_failure"
PREVIOUS_BOOT_KERNEL_LINES = "previous_boot_kernel_lines"
MACHINE_RESTART_STREAK = "machine_restart_streak"
OUT_OF_MEMORY_KILL_LINES = "out_of_memory_kill_lines"
PANIC_ON_OUT_OF_MEMORY = "vm_panic_on_oom"
PREVIOUS_PROCESS_LOG_READ_ERROR = "previous_process_log_read_error"
EVIDENCE_KEYS = (
    ENGINE_ERROR_LINE,
    LOG_OUTPUT,
    GPU_MEMORY_AT_FAILURE,
    OTHER_REPLICAS_ON_GPUS_AT_FAILURE,
    ENGINE_COMMAND,
    IMAGE_REFERENCE,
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
    CONTAINER_STATE,
    CONTAINER_EVENTS,
    LAST_STATUS,
    HOST_MEMORY_AT_FAILURE,
    PREVIOUS_BOOT_KERNEL_LINES,
    MACHINE_RESTART_STREAK,
    OUT_OF_MEMORY_KILL_LINES,
    PANIC_ON_OUT_OF_MEMORY,
    PREVIOUS_PROCESS_LOG_READ_ERROR,
)


class KnownError(BaseModel):
    """One known error, as the contract file states it."""

    model_config = _STRICT

    code: str = Field(min_length=1)
    headline: str = Field(min_length=1)
    error_class: Literal["expected", "unexpected"] = Field(alias="class")
    evidence: tuple[str, ...] = ()
    #: Per engine, the RE2 patterns the inference node matches. The control plane only
    #: carries them; it decides no code from a log.
    engine_log_lines: dict[str, tuple[str, ...]] = Field(default_factory=dict)


class _KnownErrorsFile(BaseModel):
    model_config = _STRICT

    errors: tuple[KnownError, ...]


def parse_known_errors(text: str) -> tuple[KnownError, ...]:
    """The entries of a known-errors file, refused when a rule is broken: a code listed
    twice, or an evidence key that is not one of ``EVIDENCE_KEYS``."""
    document = _KnownErrorsFile.model_validate(yaml.safe_load(text), strict=False)
    seen: set[str] = set()
    for entry in document.errors:
        if entry.code in seen:
            raise ValueError(f"code {entry.code!r} is listed twice")
        seen.add(entry.code)
        unknown = sorted(set(entry.evidence) - set(EVIDENCE_KEYS))
        if unknown:
            raise ValueError(f"code {entry.code!r} names evidence keys that do not exist: {unknown}")
    return document.errors


@cache
def known_errors() -> tuple[KnownError, ...]:
    """Every known error, in the file's order."""
    return parse_known_errors(KNOWN_ERRORS_PATH.read_text(encoding="utf-8"))


def known_error(code: str | None) -> KnownError | None:
    """The known error of a code; None without a code or for a code this release does not
    know (a newer inference node may send one)."""
    if code is None:
        return None
    for entry in known_errors():
        if entry.code == code:
            return entry
    return None
