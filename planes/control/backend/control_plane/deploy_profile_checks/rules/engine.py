"""Rules about the inference engine as the compose file starts it."""

from __future__ import annotations

import math
import re

from control_plane.deploy_profile_checks.profile_files import ProfileFiles, line_of
from control_plane.deploy_profile_checks.registry import (
    DeployContext,
    RuleNotApplicable,
    rule,
)
from control_plane.ai_deploy_compose import compose_document_mapping
from control_plane.deploy_profile_checks.report import Problem, Severity
from pydantic import BaseModel, ConfigDict

from control_plane.gpu_memory_allocation import (
    engine_memory_tolerance_bytes,
    gib_words,
    unwritable_engine_memory_settings,
    written_engine_memory_settings,
    written_engine_memory_shares,
)

#: The API paths of a chat or completions engine: the requests prefix caching serves.
_CHAT_ENDPOINT_SUFFIXES = ("/v1/chat/completions", "/v1/completions", "/v1/messages")
_PREFIX_CACHING_STATED = re.compile(r"--(?:no-)?enable-prefix-caching\b")
#: An image whose own launcher passes the flag says so in a comment naming where.
_PREFIX_CACHING_STATED_BY_LAUNCHER = re.compile(r"#\s*prefix-caching:\s*(?:on|off)\b")


@rule("engine.prefix-caching", "A vLLM chat profile states prefix caching, on or off")
def prefix_caching_stated(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """vLLM's default for prefix caching differs by version and model architecture:
    hybrid models (linear attention or Mamba layers with full attention) run without it
    before vLLM 0.28 unless the command asks for it (vllm-project/vllm#50991). A profile
    that states neither form changes behaviour unseen when its image changes."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if profile.document.runtime.engine != "vllm":
        raise RuleNotApplicable(
            f"the engine is {profile.document.runtime.engine!r}; the rule is about vLLM "
            "(SGLang and llama.cpp cache prompts unless told not to)"
        )
    endpoints = [
        endpoint
        for entry in profile.document.api.entries()
        for endpoint in entry.api.endpoints or []
    ]
    if not any(endpoint.rstrip().endswith(_CHAT_ENDPOINT_SUFFIXES) for endpoint in endpoints):
        raise RuleNotApplicable("the profile answers no chat or completions requests")
    if profile.compose_text is None:
        raise RuleNotApplicable("the compose file is not readable")
    if "--runner pooling" in profile.compose_text:
        raise RuleNotApplicable("the engine runs a pooling (embedding) model")
    if _PREFIX_CACHING_STATED.search(profile.compose_text) or (
        _PREFIX_CACHING_STATED_BY_LAUNCHER.search(profile.compose_text)
    ):
        return []
    return [
        Problem(
            rule_id="engine.prefix-caching",
            severity=Severity.WARNING,
            file=profile.compose_path,
            line=line_of(profile.compose_text, r"^\s*command:"),
            message=(
                "the engine command leaves prefix caching to vLLM's default, which "
                "differs between vLLM versions and model architectures: hybrid models "
                "(linear attention or Mamba layers) run without it before vLLM 0.28, so "
                "repeated prompts are read again on every request"
            ),
            next_step=(
                "add --enable-prefix-caching to the engine command, or "
                "--no-enable-prefix-caching with a comment saying why; for an image "
                "whose launcher sets it, a '# prefix-caching: on' comment naming where"
            ),
        )
    ]


#: vLLM's own limit on its start: its front end waits this long for its engine core, then
#: exits 1. The inference node's start period for the engine's service is this value plus
#: 30 s, so the variable decides how long a start may take.
_VLLM_START_TIMEOUT = "VLLM_ENGINE_READY_TIMEOUT_S"
_VLLM_START_TIMEOUT_DEFAULT_SECONDS = 600


@rule("engine.start-timeout", "A vLLM profile states how long its engine may take to start")
def start_timeout_stated(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """vLLM stops waiting for its engine core after 600 s unless the environment says
    otherwise, and the inference node's start period follows that value. A first start
    that compiles kernels, or weights read from a slow disk, takes longer: the replica
    fails with a timeout although nothing is wrong. Never an error: the profile stays
    deployable."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if profile.document.runtime.engine != "vllm":
        raise RuleNotApplicable(
            f"the engine is {profile.document.runtime.engine!r}; the rule is about vLLM"
        )
    if profile.compose_profile is None:
        raise RuleNotApplicable("the compose file did not parse")
    values = [
        service.environment[_VLLM_START_TIMEOUT]
        for service in profile.compose_profile.services.values()
        if service.environment and _VLLM_START_TIMEOUT in service.environment
    ]
    if any(value.strip().isdigit() and int(value) > 0 for value in values):
        return []
    if values:
        message = (
            f"{_VLLM_START_TIMEOUT} is {values[0]!r}, not a whole number of seconds above "
            f"0: vLLM cannot read it, and the inference node waits "
            f"{_VLLM_START_TIMEOUT_DEFAULT_SECONDS + 30} s for the start"
        )
    else:
        message = (
            f"the engine's environment leaves {_VLLM_START_TIMEOUT} at vLLM's default of "
            f"{_VLLM_START_TIMEOUT_DEFAULT_SECONDS} s: a start that takes longer (kernels "
            "compiled on the first start, weights read from a slow disk) fails with a "
            "timeout, and the inference node waits only that long plus 30 s"
        )
    return [
        Problem(
            rule_id="engine.start-timeout",
            severity=Severity.WARNING,
            file=profile.compose_path,
            line=line_of(profile.compose_text, rf"^\s*{_VLLM_START_TIMEOUT}:")
            or line_of(profile.compose_text, r"^\s*environment:")
            or line_of(profile.compose_text, r"^\s*command:"),
            message=message,
            next_step=(
                f'add {_VLLM_START_TIMEOUT}: "<seconds>" to the engine service\'s '
                "environment, the longest start measured with some margin (for example "
                '"3600"); the inference node waits that long plus 30 s'
            ),
        )
    ]


_PYTORCH_MEMORY_LIMIT = (
    "set PYTORCH_CUDA_ALLOC_CONF to per_process_memory_fraction:<share> in the "
    "engine's environment (PyTorch 2.10 or later; an older PyTorch refuses the option "
    "at start), where <share> is the engine booking (runtime.engine_memory_booking_bytes_"
    "per_device, or hardware.gpu.memory_bytes_per_device without one) over the GPU's "
    "memory"
)

#: The next steps name the engine booking as the amount the share is computed from: the
#: amount is stated in bytes, the share only expresses it, and on a shared GPU the share is
#: a different amount (docs/architecture/gpu-memory-allocation.md).
#: The engines that can be held to a share of each GPU's memory, by what holds them
#: (``gpu_memory_allocation`` reads each of these settings). An engine missing here has
#: no such setting -- llama.cpp's --fit-target only keeps a margin free while it sizes
#: itself at start, and Paddle's FLAGS_fraction_of_gpu_memory_to_use only sizes the
#: first chunk and grows past it -- so the rule does not judge it. Engine knowledge lives
#: in the code, one table per question beside the rules that read it.
ENGINE_MEMORY_LIMIT_NEXT_STEP = {
    "vllm": (
        "add --gpu-memory-utilization to the engine command, set to the engine booking "
        "(runtime.engine_memory_booking_bytes_per_device, or "
        "hardware.gpu.memory_bytes_per_device without one) over the GPU's memory"
    ),
    "sglang": (
        "add --mem-fraction-static to the engine command, set to the engine booking "
        "(runtime.engine_memory_booking_bytes_per_device, or "
        "hardware.gpu.memory_bytes_per_device without one) over the GPU's memory"
    ),
    "diffusers": _PYTORCH_MEMORY_LIMIT,
    "diffusers-torchao": _PYTORCH_MEMORY_LIMIT,
    "ltx-pipelines": _PYTORCH_MEMORY_LIMIT,
}


class _SuggestedShare(BaseModel):
    """The share of the profile's GPU product that tells the engine its booking, as a
    next step writes it: two decimals, rounded down, so the engine is never told more."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    share: float
    booking_bytes: int
    gpu_words: str
    total_bytes: int

    @property
    def written(self) -> str:
        return f"{self.share:.2f}"

    def words(self) -> str:
        return (
            f"{self.written} on {self.gpu_words} ({gib_words(self.booking_bytes)} of its "
            f"{gib_words(self.total_bytes)})"
        )


def _suggested_share(profile: ProfileFiles, context: DeployContext) -> _SuggestedShare | None:
    """The share a next step can name: the engine booking (else the hardware booking)
    over the memory of the profile's GPU product, from the hardware catalog. None where
    the catalog cannot say (no catalog, a product it does not list, a MIG slice): the
    next step then names the amounts instead of a number."""
    if profile.document is None or profile.document.hardware.gpu is None:
        return None
    gpu = profile.document.hardware.gpu
    if gpu.mig_profile is not None or context.hardware_catalog is None:
        return None
    product = context.hardware_catalog.product(gpu.product)
    if product is None or product.kind != "gpu":
        return None
    engine_booking = profile.document.runtime.engine_memory_booking_bytes_per_device
    booking = engine_booking if engine_booking is not None else gpu.memory_bytes_per_device
    share = math.floor(booking / product.memory_bytes * 100) / 100
    return _SuggestedShare(
        share=share,
        booking_bytes=booking,
        gpu_words=f"each {product.display_name}",
        total_bytes=product.memory_bytes,
    )


@rule("engine.gpu-memory-limit", "The engine is held to the GPU memory the profile allocates")
def gpu_memory_limited(profile: ProfileFiles, context: DeployContext) -> list[Problem]:
    """The sentence the deploy page shows once for the profile
    (``replica_placement.unlimited_engine_memory_warning``), as a finding: only for an
    engine that has a setting to hold it, which the profile leaves out."""
    if profile.compose_profile is None:
        raise RuleNotApplicable("the compose file did not parse")
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    gpu = profile.document.hardware.gpu
    if gpu is None:
        raise RuleNotApplicable("the profile uses no GPU")
    engine = profile.document.runtime.engine
    next_step = ENGINE_MEMORY_LIMIT_NEXT_STEP.get(engine)
    if next_step is None:
        raise RuleNotApplicable(
            f"the {engine} engine has no setting that caps its share of a GPU's memory"
        )
    from control_plane.replica_placement import unlimited_engine_memory_warning

    warning = unlimited_engine_memory_warning(
        profile.compose_profile, gpu.memory_bytes_per_device, None
    )
    if warning is None:
        return []
    suggested = _suggested_share(profile, context)
    if suggested is not None:
        next_step = f"{next_step}: {suggested.words()}"
    return [
        Problem(
            rule_id="engine.gpu-memory-limit",
            severity=Severity.WARNING,
            file=profile.compose_path,
            line=line_of(profile.compose_text, r"^\s*command:"),
            message=warning,
            next_step=next_step,
        )
    ]


def _engine_booking_words(profile: ProfileFiles) -> str:
    """The booking the engine is told, as the profile states it."""
    assert profile.document is not None and profile.document.hardware.gpu is not None
    if profile.document.runtime.engine_memory_booking_bytes_per_device is not None:
        return "the engine booking (runtime.engine_memory_booking_bytes_per_device)"
    return (
        "the hardware booking (hardware.gpu.memory_bytes_per_device), as the profile states "
        "no engine booking (runtime.engine_memory_booking_bytes_per_device)"
    )


def _gpu_engine_profile(profile: ProfileFiles) -> None:
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if profile.compose_profile is None or profile.compose_text is None:
        raise RuleNotApplicable("the compose file did not parse")
    if profile.document.hardware.gpu is None:
        raise RuleNotApplicable("the profile uses no GPU")


@rule(
    "engine.gpu-memory-share-written",
    "The engine's share of GPU memory is written at deploy from the booking",
)
def gpu_memory_share_written(profile: ProfileFiles, context: DeployContext) -> list[Problem]:
    """A hint where the compose file sets a memory share the deploy replaces with
    another one, so the author knows the value written there is not the one the engine
    runs with (docs/architecture/gpu-memory-allocation.md, "The flag the deploy writes").

    Silent where the written value already comes out at the booking on the profile's GPU
    product, within the tolerance ``replica.engine-gpu-memory`` allows: the compose file
    then says what the engine runs with. The flag stays in the file either way: the
    deploy replaces only a setting that is there, and without one the engine is held to
    nothing (``engine.gpu-memory-limit``)."""
    _gpu_engine_profile(profile)
    assert profile.compose_text is not None
    compose = compose_document_mapping(profile.compose_text.encode("utf-8"), "the compose file")
    settings = written_engine_memory_settings(compose)
    if not settings:
        raise RuleNotApplicable("the deploy writes no memory share for this compose file")
    named = " and ".join(settings)
    suggested = _suggested_share(profile, context)
    if suggested is not None:
        shares = written_engine_memory_shares(compose)
        if shares and all(
            abs(share * suggested.total_bytes - suggested.booking_bytes)
            <= engine_memory_tolerance_bytes(suggested.total_bytes)
            for share in shares
        ):
            return []
    keep = (
        f"keep {named} in the compose file and set it to {suggested.words()}"
        if suggested is not None
        else f"keep {named} in the compose file and set it to that amount over the GPU's memory"
    )
    return [
        Problem(
            rule_id="engine.gpu-memory-share-written",
            severity=Severity.HINT,
            file=profile.compose_path,
            line=line_of(profile.compose_text, re.escape(settings[0])),
            message=(
                f"the value of {named} is replaced at deploy: the engine is told "
                f"{_engine_booking_words(profile)}, as a share of each chosen GPU's memory"
            ),
            next_step=(
                "the amount is set in ai-deploy.yaml (runtime.engine_memory_booking_bytes_"
                f"per_device); {keep}, so the file says what the engine runs with. Do not "
                "remove it: the deploy replaces only a setting that is there, and without one "
                "the engine is held to nothing"
            ),
        )
    ]



@rule(
    "engine.gpu-memory-share-computed",
    "The deploy can write the engine's share of GPU memory",
)
def gpu_memory_share_computed(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A warning where the engine's share is an expression the deploy cannot replace
    (``gpu_memory_utilization=float(...)`` in Python code): the engine then takes what
    the expression says, not the booking."""
    _gpu_engine_profile(profile)
    assert profile.compose_text is not None
    settings = unwritable_engine_memory_settings(
        compose_document_mapping(profile.compose_text.encode("utf-8"), "the compose file")
    )
    if not settings:
        raise RuleNotApplicable("every share the engine is given can be written at deploy")
    named = " and ".join(settings)
    return [
        Problem(
            rule_id="engine.gpu-memory-share-computed",
            severity=Severity.WARNING,
            file=profile.compose_path,
            line=line_of(profile.compose_text, re.escape(settings[0])),
            message=(
                f"the value of {named} is computed when the engine starts, so the deploy "
                "cannot write the share from the booking: the engine takes what the "
                "expression says, which may be more than the replica books"
            ),
            next_step=(
                "give the engine a number or a variable there (the deploy replaces either), "
                "and set the amount in ai-deploy.yaml "
                "(runtime.engine_memory_booking_bytes_per_device)"
            ),
        )
    ]


#: The KV cache type the next step names first for each engine: FP8
#: (docs/guides/models-and-deployments/adding-a-new-model.md, "Precision: FP8 by default"). An
#: engine missing here has no --kv-cache-dtype option, so the rule does not judge it.
_KV_CACHE_DTYPE_SUGGESTED = {
    "vllm": "fp8",
    "sglang": "fp8_e4m3",
}
_KV_CACHE_DTYPE_VALUE = re.compile(r"--kv-cache-dtype(?:=|\s+)[\"']?([A-Za-z0-9_]+)")
#: The value that names no type: the engine then chooses one, and its choice differs
#: between engine versions, models and GPUs.
_KV_CACHE_DTYPE_ENGINE_CHOOSES = "auto"


def _kv_cache_dtype_next_step(suggested: str) -> str:
    return (
        f"write --kv-cache-dtype {suggested}; where the publisher or the engine advises "
        "against FP8 for this model, the engine refuses it on this GPU, or the answers lose "
        "quality, name the 16-bit type itself (--kv-cache-dtype bfloat16) with a comment "
        "naming that reason. Never write auto and never leave the option out"
    )


@rule("engine.kv-cache-dtype", "The engine command names the KV cache's type")
def kv_cache_dtype_stated(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A hint where a vLLM or SGLang command leaves out --kv-cache-dtype or sets it to
    ``auto``: the engine then chooses the type, and a default can change with the engine
    version, the model or the GPU without a change in the profile. Any named type (fp8,
    fp8_e4m3, bfloat16, ...) clears it; which type is right for the model is the tuning
    guide's question, not this rule's."""
    _gpu_engine_profile(profile)
    assert profile.document is not None and profile.compose_text is not None
    engine = profile.document.runtime.engine
    suggested = _KV_CACHE_DTYPE_SUGGESTED.get(engine)
    if suggested is None:
        raise RuleNotApplicable(f"the {engine} engine has no --kv-cache-dtype option")
    if "--runner pooling" in profile.compose_text:
        raise RuleNotApplicable("the engine runs a pooling (embedding) model")
    values = _KV_CACHE_DTYPE_VALUE.findall(_engine_arguments_text(profile))
    if any(value.lower() == _KV_CACHE_DTYPE_ENGINE_CHOOSES for value in values):
        return [
            Problem(
                rule_id="engine.kv-cache-dtype",
                severity=Severity.HINT,
                file=profile.compose_path,
                line=line_of(profile.compose_text, r"--kv-cache-dtype"),
                message=(
                    "the engine command sets the KV cache's type to auto, so the engine "
                    "chooses it: the choice can change with the engine version, the model "
                    "or the GPU, and with it how many tokens the KV cache holds"
                ),
                next_step=_kv_cache_dtype_next_step(suggested),
            )
        ]
    if values:
        return []
    return [
        Problem(
            rule_id="engine.kv-cache-dtype",
            severity=Severity.HINT,
            file=profile.compose_path,
            line=line_of(profile.compose_text, r"^\s*command:"),
            message=(
                "the engine command does not name the KV cache's type, so the engine "
                "chooses it: the choice can change with the engine version, the model or "
                "the GPU, and with it how many tokens the KV cache holds"
            ),
            next_step=_kv_cache_dtype_next_step(suggested),
        )
    ]


#: Settings that fix the KV cache's size apart from the engine's share of GPU memory.
#: SGLang's token cap applies as the smaller of the two: the share still holds the
#: engine, and booked memory above the cap stays unused. vLLM's byte size replaces the
#: share for the KV cache (vLLM: "kv_cache_memory_bytes (when not-None) ignores
#: gpu_memory_utilization"), so the share no longer holds what the engine takes.
_SGLANG_TOKEN_CAP = re.compile(r"--max-total-tokens(?:=|\s+|\b)")
_VLLM_KV_BYTES = re.compile(r"--kv-cache-memory(?:-bytes)?(?:=|\s+|\b)")


def _engine_arguments_text(profile: ProfileFiles) -> str:
    """Every argument of every service, a script's comment lines left out: an option
    written in a comment does not run."""
    assert profile.compose_profile is not None
    text = "\n".join(
        str(item)
        for service in profile.compose_profile.services.values()
        for item in [*(service.entrypoint or []), *(service.command or [])]
    )
    return "\n".join(line for line in text.splitlines() if not line.lstrip().startswith("#"))


@rule(
    "engine.kv-cache-size-fixed",
    "The KV cache's size follows the engine's share of GPU memory",
)
def kv_cache_size_fixed(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A warning where a setting fixes the KV cache's size apart from the booking:
    SGLang's --max-total-tokens leaves booked memory unused when it is the smaller limit
    (fewer requests fit at once than the booking would carry), and vLLM's
    --kv-cache-memory-bytes replaces the share for the KV cache, so the booking no longer
    holds the engine. Never an error: the profile stays deployable."""
    _gpu_engine_profile(profile)
    assert profile.compose_text is not None
    arguments = _engine_arguments_text(profile)
    problems: list[Problem] = []
    if _SGLANG_TOKEN_CAP.search(arguments):
        problems.append(
            Problem(
                rule_id="engine.kv-cache-size-fixed",
                severity=Severity.WARNING,
                file=profile.compose_path,
                line=line_of(profile.compose_text, r"^(?![ \t]*#).*--max-total-tokens"),
                message=(
                    "--max-total-tokens caps the KV cache at a number of tokens; SGLang uses "
                    "the smaller of that cap and what its share of GPU memory holds, so when "
                    "the cap is smaller, GPU memory booked for the model stays unused and "
                    "fewer requests run at once than the booking would carry"
                ),
                next_step=(
                    "remove --max-total-tokens and size the engine with the engine booking "
                    "(runtime.engine_memory_booking_bytes_per_device); keep it only to "
                    "limit the KV cache on purpose, and lower the bookings to what the "
                    "replica then holds, measured under load"
                ),
            )
        )
    if _VLLM_KV_BYTES.search(arguments):
        problems.append(
            Problem(
                rule_id="engine.kv-cache-size-fixed",
                severity=Severity.WARNING,
                file=profile.compose_path,
                line=line_of(profile.compose_text, r"^(?![ \t]*#).*--kv-cache-memory"),
                message=(
                    "--kv-cache-memory-bytes sets the KV cache's size in bytes and makes vLLM "
                    "ignore --gpu-memory-utilization for it, so the share the deploy writes "
                    "from the booking no longer holds what the engine takes: the replica "
                    "can hold more than it booked, or leave booked memory unused"
                ),
                next_step=(
                    "remove --kv-cache-memory-bytes and size the engine with the engine "
                    "booking (runtime.engine_memory_booking_bytes_per_device)"
                ),
            )
        )
    if not problems:
        raise RuleNotApplicable("no setting fixes the KV cache's size")
    return problems


#: The engine is started by this compose file with options of its own, and not by a
#: script or an image that hides them.
_ENGINE_STARTED_HERE = re.compile(r"\bvllm serve\b|\bsglang serve\b|--model(?:-path)?\b")


def _engine_command(profile: ProfileFiles, engines: tuple[str, ...]) -> tuple[str, str]:
    """The engine's name and its arguments, for a rule about ``engines``' options."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    engine = profile.document.runtime.engine
    if engine not in engines:
        raise RuleNotApplicable(f"the engine is {engine!r}; the rule is about {', '.join(engines)}")
    if profile.compose_profile is None or profile.compose_text is None:
        raise RuleNotApplicable("the compose file did not parse")
    arguments = _engine_arguments_text(profile)
    if _ENGINE_STARTED_HERE.search(arguments) is None:
        raise RuleNotApplicable("the engine's options are not in the compose file")
    return engine, arguments


@rule("engine.metrics", "The engine states its metrics")
def engine_metrics(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """SGLang serves metrics only when asked to; vLLM does unless its statistics are
    switched off."""
    engine, arguments = _engine_command(profile, ("vllm", "sglang"))
    assert profile.compose_text is not None
    if engine == "sglang":
        if re.search(r"--enable-metrics\b", arguments):
            return []
        line = line_of(profile.compose_text, r"^\s*command:")
        cause, next_step = (
            "SGLang serves no metrics without --enable-metrics",
            "add --enable-metrics to the engine command",
        )
    else:
        if not re.search(r"--disable-log-stats\b", arguments):
            return []
        line = line_of(profile.compose_text, r"^(?![ \t]*#).*--disable-log-stats")
        cause, next_step = (
            "--disable-log-stats switches vLLM's metrics off",
            "remove --disable-log-stats from the engine command",
        )
    return [
        Problem(
            rule_id="engine.metrics",
            severity=Severity.WARNING,
            file=profile.compose_path,
            line=line,
            message=(
                f"{cause}, so the control plane has no KV cache usage, no prefix cache hit "
                "rate and no waiting requests for this model"
            ),
            next_step=next_step,
        )
    ]


#: The option that makes each engine state a request's cached prompt tokens in its answer.
_CACHED_TOKENS_OPTION = {
    "vllm": "--enable-prompt-tokens-details",
    "sglang": "--enable-cache-report",
}


@rule("engine.cached-tokens-reported", "The engine's answers state their cached prompt tokens")
def cached_tokens_reported(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A hint: the model works the same, and its hit rate per replica needs only the
    engine's metrics."""
    engine, arguments = _engine_command(profile, tuple(_CACHED_TOKENS_OPTION))
    assert profile.compose_text is not None
    option = _CACHED_TOKENS_OPTION[engine]
    if re.search(rf"{option}\b", arguments):
        return []
    return [
        Problem(
            rule_id="engine.cached-tokens-reported",
            severity=Severity.HINT,
            file=profile.compose_path,
            line=line_of(profile.compose_text, r"^\s*command:"),
            message=(
                "the engine's answers do not state how many prompt tokens came from the "
                "prefix cache, so clients do not see it and the hit rate per API gateway key "
                "is unknown; the hit rate per replica comes from the engine's metrics instead"
            ),
            next_step=f"add {option} to the engine command if you want these figures",
        )
    ]
