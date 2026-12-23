"""Rules about the GPUs a profile runs on: the product it names, how many GPUs a
replica runs on, and the memory its engine takes on each of them."""

from __future__ import annotations

from control_plane.deploy_profile_checks.profile_files import ProfileFiles, line_of
from control_plane.deploy_profile_checks.registry import (
    DeployContext,
    RuleNotApplicable,
    RuleScope,
    rule,
)
from control_plane.deploy_profile_checks.report import Problem, Severity
from control_plane.ai_deploy_compose import compose_document_mapping
from control_plane.gpu_memory_allocation import (
    deploy_writes_engine_memory_share,
    engine_gpu_memory_fraction,
    engine_memory_tolerance_bytes,
    gib_words,
)


def _marker_file(profile: ProfileFiles) -> str:
    return profile.marker_path or "ai-deploy.yaml"


def _gpu_line(profile: ProfileFiles) -> int | None:
    return line_of(profile.marker_text, r"^\s*gpu:")


@rule("hardware.gpu-product", "The hardware catalog lists the GPU product and MIG slice")
def gpu_product_listed(profile: ProfileFiles, context: DeployContext) -> list[Problem]:
    """The product (and MIG slice) the profile is qualified on, looked up in the
    hardware catalog as it is now: a product added later checks every profile.

    A product the hardware catalog does not list is a hint, never a warning: the
    hardware catalog is this release's own, and a model catalog is read by control
    planes of many releases, so a profile for a GPU a later release added is correct
    here. The hint names that cause first, and the misspelt name second."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    gpu = profile.document.hardware.gpu
    if gpu is None:
        raise RuleNotApplicable("the profile uses no GPU")
    if context.hardware_catalog is None:
        raise RuleNotApplicable("this check was run without the hardware catalog")
    product = context.hardware_catalog.product(gpu.product)

    def finding(message: str, next_step: str, severity: Severity = Severity.WARNING) -> list[Problem]:
        return [
            Problem(
                rule_id="hardware.gpu-product",
                severity=severity,
                file=_marker_file(profile),
                line=_gpu_line(profile),
                message=message,
                next_step=next_step,
            )
        ]

    if product is None:
        return finding(
            f"the profile is qualified on {gpu.product!r}, a hardware product the "
            "hardware catalog of this control plane does not list: a later release may "
            "have added it. The profile deploys the same; only the GPU memory its engine "
            "takes could not be checked against the memory it allocates",
            "update the control plane on the Updates page if a later release lists the "
            "product; if you wrote the profile and the name is misspelt, name a product "
            "the hardware catalog lists in hardware.gpu.product",
            # A hint, not a warning: the product list is this release's own, a later release may list it.
            Severity.HINT,
        )
    if product.kind != "gpu":
        return finding(
            f"hardware.gpu.product names {gpu.product!r}, which the hardware catalog "
            f"lists as a {product.kind}, not a GPU",
            "name a GPU product in hardware.gpu.product",
        )
    mig_profile_name = gpu.mig_profile
    if mig_profile_name is None:
        return []
    names = product.nvidia.mig_profile_names if product.nvidia is not None else ()
    if mig_profile_name in names:
        return []
    return finding(
        f"the profile needs a {mig_profile_name} MIG slice of a {product.display_name}, "
        "which the hardware catalog does not list for that GPU (it lists: "
        f"{', '.join(names) or 'none'})",
        "name one of the listed slices in hardware.gpu.nvidia.mig_profile",
    )


@rule(
    "replica.gpu-count",
    "A replica runs on as many GPUs as the profile is qualified on",
    RuleScope.REPLICA,
)
def replica_gpu_count(profile: ProfileFiles, context: DeployContext) -> list[Problem]:
    """A GPU count other than the qualified one is advice, never a refusal: the operator
    may know the model fits, and the plan names exactly the GPUs they chose."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if context.placeholder:
        raise RuleNotApplicable("no GPUs were chosen: this is judged when a replica is deployed")
    gpu = profile.document.hardware.gpu
    chosen = len(context.gpu_uuids)
    if gpu is None:
        if chosen == 0:
            return []
        message = (
            f"the model runs without a GPU, but {chosen} GPU(s) were selected; the "
            "service does not use them"
        )
        next_step = (
            "if that was not intended, undeploy it and deploy it again without selecting GPUs"
        )
    elif chosen == gpu.count:
        return []
    elif chosen == 0:
        message = (
            f"no GPU was selected, but the model is qualified on {gpu.count} {gpu.product} "
            f"GPU(s) with {gib_words(gpu.memory_bytes_per_device)} of memory each; the "
            "replica is deployed without a GPU (the GPU reservation is removed from its "
            "compose file), so the service most likely fails to start"
        )
        next_step = f"select {gpu.count} GPU(s) for this replica"
    else:
        message = (
            f"the model is qualified on {gpu.count} {gpu.product} GPU(s) with "
            f"{gib_words(gpu.memory_bytes_per_device)} of memory each, but {chosen} were selected; the "
            "service may fail to start or run slower than qualified"
        )
        next_step = (
            f"if it does, undeploy it and deploy it again on exactly {gpu.count} GPU(s)"
        )
    return [
        Problem(
            rule_id="replica.gpu-count",
            severity=Severity.WARNING,
            file=None,
            line=None,
            message=message,
            next_step=next_step,
        )
    ]


@rule(
    "replica.engine-gpu-memory",
    "The engine is told the GPU memory the profile books for it",
    RuleScope.REPLICA,
)
def engine_takes_what_it_allocates(
    profile: ProfileFiles, context: DeployContext
) -> list[Problem]:
    """The engine's memory flag must come out at the engine booking.

    A replica has two bookings on each GPU (docs/architecture/gpu-memory-allocation.md):
    the engine booking (``runtime.engine_memory_booking_bytes_per_device``), what the
    engine is told to use, and the hardware booking (``hardware.gpu.memory_bytes_per_device``),
    what the replica holds, the engine's measured overshoot under load included. The
    flag is held to the engine booking; a profile that states none is held to the
    hardware booking, as before the engine booking existed.

    The deploy writes the flag from the engine booking and each chosen GPU's memory when
    it renders the plan (``deployment_plans.engine_memory_share_of``), for vLLM's
    ``--gpu-memory-utilization``, ``GPU_MEMORY_UTILIZATION`` and PyTorch's
    ``per_process_memory_fraction``: what the profile writes there is replaced, so this
    rule does not judge it. It judges the flags the deploy runs as written: SGLang's
    ``--mem-fraction-static`` (a share of the memory free when the engine starts, so on a
    GPU another replica shares the same 0.83 is far less than on an empty one), and the
    flags of a profile with several GPU-using services. A
    disagreement is always a defect of the flag, never of the booking: do not "fix" a
    profile by moving a booking to match the flag.

    This rule applies the flag to the whole GPU's memory, which is the amount it takes
    on an empty GPU only: on placeholder GPUs the hardware catalog's figure for the
    product, on a deploy each chosen GPU's own."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if profile.compose_profile is None:
        raise RuleNotApplicable("the compose file did not parse")
    gpu = profile.document.hardware.gpu
    if gpu is None:
        raise RuleNotApplicable("the profile uses no GPU")
    fraction = engine_gpu_memory_fraction(profile.compose_profile)
    if fraction is None:
        raise RuleNotApplicable(
            "the engine sets no share of GPU memory (engine.gpu-memory-limit judges that)"
        )
    if profile.compose_text is not None and deploy_writes_engine_memory_share(
        compose_document_mapping(profile.compose_text.encode("utf-8"), "the compose file")
    ):
        raise RuleNotApplicable(
            "the deploy writes the engine's share of GPU memory from the engine booking "
            "and each GPU's memory; the value in the compose file is replaced"
        )
    engine_booking = profile.document.runtime.engine_memory_booking_bytes_per_device
    booking = engine_booking if engine_booking is not None else gpu.memory_bytes_per_device
    booking_field = (
        "runtime.engine_memory_booking_bytes_per_device"
        if engine_booking is not None
        else "hardware.gpu.memory_bytes_per_device"
    )
    # The GPU (or GPUs) the share is applied to, and how to name each in the message.
    totals: list[tuple[str, int]] = []
    if context.placeholder:
        if gpu.mig_profile is not None:
            raise RuleNotApplicable(
                "the profile runs on a MIG slice, whose memory the listing does not know"
            )
        if context.hardware_catalog is None:
            raise RuleNotApplicable("this check was run without the hardware catalog")
        product = context.hardware_catalog.product(gpu.product)
        if product is None or product.kind != "gpu":
            raise RuleNotApplicable(
                f"the hardware catalog lists no GPU {gpu.product!r} to take the memory of "
                "(hardware.gpu-product says why)"
            )
        totals.append((f"each {product.display_name}", product.memory_bytes))
    else:
        for gpu_uuid in context.gpu_uuids:
            total = context.gpu_total_memory_bytes_by_uuid.get(gpu_uuid)
            if total is not None:
                totals.append((f"GPU {gpu_uuid}", total))
        if not totals:
            raise RuleNotApplicable("no chosen GPU reported its memory size")
    problems: list[Problem] = []
    for gpu_words, total in totals:
        engine_takes = int(fraction * total)
        if abs(engine_takes - booking) <= engine_memory_tolerance_bytes(total):
            continue
        consequence = (
            "so it may crowd out other replicas on that GPU"
            if engine_takes > booking
            else "so memory booked for it stays unused"
        )
        problems.append(
            Problem(
                rule_id="replica.engine-gpu-memory",
                severity=Severity.WARNING,
                file=profile.compose_path,
                line=line_of(profile.compose_text, r"^\s*command:"),
                message=(
                    f"the engine is set to take {gib_words(engine_takes)} of {gpu_words} "
                    f"({fraction:g} of its {gib_words(total)}), but the profile books "
                    f"{gib_words(booking)} for the engine on each GPU ({booking_field}), "
                    f"{consequence}"
                ),
                next_step=(
                    f"{booking_field} is the amount the engine is told; set the engine's "
                    "memory share to match it, never the other way round. Until then, "
                    "deploy it on GPUs nothing else runs on"
                ),
            )
        )
    return problems


def _measured_line(profile: ProfileFiles) -> int | None:
    return line_of(profile.marker_text, r"^\s*measured_gpu_memory_bytes_per_device:")


@rule(
    "runtime.measured-gpu-memory-missing",
    "The profile says how its engine uses the GPU memory it books",
)
def measured_gpu_memory_missing(
    profile: ProfileFiles, _context: DeployContext
) -> list[Problem]:
    """A hint, never more: the breakdown informs users, and a profile deploys without
    it. The ``measure-gpu-memory`` skill measures it."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if profile.document.hardware.gpu is None:
        raise RuleNotApplicable("the profile uses no GPU")
    if profile.document.runtime.measured_gpu_memory_bytes_per_device is not None:
        return []
    return [
        Problem(
            rule_id="runtime.measured-gpu-memory-missing",
            severity=Severity.HINT,
            file=_marker_file(profile),
            line=line_of(profile.marker_text, r"^runtime:"),
            message=(
                "the profile does not say how its engine uses GPU memory at its peak "
                "(weights, KV cache, CUDA graphs, overhead), so users see only the booking"
            ),
            next_step=(
                "deploy the profile, benchmark it, read the engine's start-up lines and the "
                "replica's peak GPU memory, and write "
                "runtime.measured_gpu_memory_bytes_per_device; the DevOps agent's "
                "measure-gpu-memory skill does this"
            ),
        )
    ]


@rule(
    "runtime.measured-gpu-memory-sum",
    "The measured peak GPU memory stays within the hardware booking",
)
def measured_gpu_memory_sum(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """The parts add up to the measured peak, which must stay at or below the hardware
    booking: a replica that holds more than its booking takes memory its neighbours on
    the GPU were promised. A warning, never an error: the deploy books
    ``memory_bytes_per_device`` either way."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    measured = profile.document.runtime.measured_gpu_memory_bytes_per_device
    if measured is None:
        raise RuleNotApplicable("the profile states no measured GPU memory")
    gpu = profile.document.hardware.gpu
    if gpu is None:
        return [
            Problem(
                rule_id="runtime.measured-gpu-memory-sum",
                severity=Severity.WARNING,
                file=_marker_file(profile),
                line=_measured_line(profile),
                message=(
                    "runtime.measured_gpu_memory_bytes_per_device describes GPU memory, "
                    "but the profile names no GPU in hardware.gpu"
                ),
                next_step=(
                    "remove the measured GPU memory, or name the GPU the profile was "
                    "measured on in hardware.gpu"
                ),
            )
        ]
    booking = gpu.memory_bytes_per_device
    peak = measured.peak_bytes()
    if peak <= booking:
        return []
    return [
        Problem(
            rule_id="runtime.measured-gpu-memory-sum",
            severity=Severity.WARNING,
            file=_marker_file(profile),
            line=_measured_line(profile),
            message=(
                f"the measured peak is {peak} bytes ({gib_words(peak)}), "
                f"{peak - booking} bytes more than the hardware booking of {booking} bytes "
                f"({gib_words(booking)}) in hardware.gpu.memory_bytes_per_device, so a "
                "replica takes memory its neighbours on the GPU were promised"
            ),
            next_step=(
                "raise hardware.gpu.memory_bytes_per_device above the measured peak, with "
                "a margin, or lower the engine booking and measure again"
            ),
        )
    ]


@rule(
    "runtime.engine-memory-booking",
    "The engine booking is below the hardware booking",
)
def engine_booking_below_hardware_booking(
    profile: ProfileFiles, _context: DeployContext
) -> list[Problem]:
    """The engine is told the engine booking and takes more under load; the hardware
    booking is what the replica holds, so it must be the larger. An engine booking at or
    above it leaves no room for the overshoot: a warning, never an error, because the
    deploy books ``memory_bytes_per_device`` either way."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    engine_booking = profile.document.runtime.engine_memory_booking_bytes_per_device
    if engine_booking is None:
        raise RuleNotApplicable("the profile states no engine booking")
    gpu = profile.document.hardware.gpu
    if gpu is None:
        raise RuleNotApplicable("the profile uses no GPU")
    hardware_booking = gpu.memory_bytes_per_device
    if engine_booking < hardware_booking:
        return []
    return [
        Problem(
            rule_id="runtime.engine-memory-booking",
            severity=Severity.WARNING,
            file=_marker_file(profile),
            line=line_of(profile.marker_text, r"^\s*engine_memory_booking_bytes_per_device:"),
            message=(
                f"the engine booking of {gib_words(engine_booking)} "
                "(runtime.engine_memory_booking_bytes_per_device) is not below the hardware "
                f"booking of {gib_words(hardware_booking)} (hardware.gpu.memory_bytes_per_device): "
                "engines take more than they are told under load, so the replica would hold "
                "more than it books"
            ),
            next_step=(
                "lower the engine booking, or raise the hardware booking above the peak "
                "measured while the profile is benchmarked"
            ),
        )
    ]
