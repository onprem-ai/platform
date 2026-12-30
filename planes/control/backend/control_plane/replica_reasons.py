"""The short, stable reasons an operator sees about a replica: before a deploy (a
warning on the deploy page) and after it (why a replica failed, on the Servers page).

Operators scan, they do not read. Every warning and every failure therefore carries a
**code** (contract vocabulary, the same in the API, MCP, the UI and the error reports
filter) and a **headline** of a few words ("Not enough VRAM"), shown bold beside an
alert icon. The complete text (``Cause:``/``Fix:`` lines) stays one click away.

This module holds the warnings' headlines. A failure code's headline is in the known errors
(contracts/error-codes/known-errors.yaml); a test fails for a node code the list lacks.
"""

from pydantic import BaseModel, ConfigDict

from control_plane.known_errors import known_error

_STRICT = ConfigDict(extra="forbid", strict=True)


class ReplicaWarning(BaseModel):
    """One thing about a replica's placement that deserves a second look. Advice, never
    a refusal: the deploy goes ahead."""

    model_config = _STRICT

    #: Stable vocabulary: a code of ``PLACEMENT_WARNING_HEADLINES``, or a deploy
    #: profile checker rule id (``replica.gpu-count``).
    code: str
    #: A few words for the bold line: "Not enough VRAM".
    headline: str
    #: The complete text, laid out in keyword lines (what, ``Cause:``, ``Fix:``).
    message: str


# Placement warnings: judged by the control plane before and at the deploy.
GPU_VRAM_INSUFFICIENT = "gpu-vram-insufficient"
GPU_VRAM_SIZE_UNREPORTED = "gpu-vram-size-unreported"
GPU_PRODUCT_MISMATCH = "gpu-product-mismatch"
GPU_PRODUCT_UNKNOWN = "gpu-product-unknown"
GPU_NOT_REPORTED = "gpu-not-reported"
GPU_ALREADY_IN_LIST = "gpu-already-in-list"
NVIDIA_DRIVER_TOO_OLD = "nvidia-driver-too-old"
NVIDIA_DRIVER_UNREPORTED = "nvidia-driver-unreported"
CUDA_VERSION_TOO_OLD = "cuda-version-too-old"
CUDA_VERSION_UNREPORTED = "cuda-version-unreported"
ENGINE_MEMORY_UNLIMITED = "engine-memory-unlimited"
HOST_RAM_INSUFFICIENT = "host-ram-insufficient"
HOST_RAM_SIZE_UNREPORTED = "host-ram-size-unreported"
CONTAINER_MEMORY_LIMIT_ABOVE_HOST_RAM = "container-memory-limit-above-host-ram"
DISK_SPACE_INSUFFICIENT = "disk-space-insufficient"

PLACEMENT_WARNING_HEADLINES: dict[str, str] = {
    GPU_VRAM_INSUFFICIENT: "Not enough VRAM",
    GPU_VRAM_SIZE_UNREPORTED: "VRAM size unknown",
    GPU_PRODUCT_MISMATCH: "Other GPU model",
    GPU_PRODUCT_UNKNOWN: "Unknown GPU model",
    GPU_NOT_REPORTED: "GPU missing",
    GPU_ALREADY_IN_LIST: "GPU used twice",
    NVIDIA_DRIVER_TOO_OLD: "NVIDIA driver too old",
    NVIDIA_DRIVER_UNREPORTED: "NVIDIA driver unknown",
    CUDA_VERSION_TOO_OLD: "CUDA too old",
    CUDA_VERSION_UNREPORTED: "CUDA version unknown",
    ENGINE_MEMORY_UNLIMITED: "No VRAM limit",
    HOST_RAM_INSUFFICIENT: "Not enough host RAM",
    HOST_RAM_SIZE_UNREPORTED: "Host RAM size unknown",
    CONTAINER_MEMORY_LIMIT_ABOVE_HOST_RAM: "Limit above host RAM",
    DISK_SPACE_INSUFFICIENT: "Not enough disk space",
}

# Deploy profile checker findings, by rule id: what the profile says about the GPUs
# a replica runs on, and about the profile as a whole.
PROFILE_CHECK_HEADLINES: dict[str, str] = {
    "replica.gpu-count": "Wrong GPU count",
    "replica.engine-gpu-memory": "Engine VRAM mismatch",
    "hardware.gpu-product": "Unknown GPU model",
    "engine.gpu-memory-limit": "No VRAM limit",
    "engine.gpu-memory-share-written": "Engine VRAM mismatch",
    "engine.gpu-memory-share-computed": "Engine VRAM mismatch",
    "engine.kv-cache-dtype": "KV cache type",
    "engine.kv-cache-size-fixed": "KV cache size",
    "engine.prefix-caching": "Prefix caching off",
    "engine.metrics": "No engine metrics",
    "engine.cached-tokens-reported": "Cached tokens not stated",
    "runtime.measured-gpu-memory-missing": "VRAM not measured",
    "runtime.measured-gpu-memory-sum": "VRAM figures disagree",
    "runtime.engine-memory-booking": "Engine VRAM booking",
}

PROFILE_CHECK_FALLBACK_HEADLINE = "Deploy profile check"

# Replica failures: the codes the inference node sends in the replica's error.
# Replica failures: their headlines are the known errors' (control_plane.known_errors,
# contracts/error-codes/known-errors.yaml), the list both planes read.
REPLICA_FAILURE_FALLBACK_HEADLINE = "Failed"


def placement_warning(code: str, message: str) -> ReplicaWarning:
    """A placement warning of one of this module's codes, with its headline."""
    return ReplicaWarning(code=code, headline=PLACEMENT_WARNING_HEADLINES[code], message=message)


def profile_check_warning(rule_id: str, message: str) -> ReplicaWarning:
    """A deploy profile checker finding as a warning; its rule id is its code."""
    return ReplicaWarning(
        code=rule_id,
        headline=PROFILE_CHECK_HEADLINES.get(rule_id, PROFILE_CHECK_FALLBACK_HEADLINE),
        message=message,
    )


def replica_failure_headline(code: str | None) -> str | None:
    """The headline of a replica failure's code; None without a code. An unknown code
    (a newer inference node) still gets a headline, never nothing."""
    if code is None:
        return None
    known = known_error(code)
    return known.headline if known is not None else REPLICA_FAILURE_FALLBACK_HEADLINE
