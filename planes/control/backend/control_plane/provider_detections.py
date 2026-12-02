"""The inference node's provider detections, as reported in NodeHello.

The capability-based detection contract of
docs/architecture/hardware-detection.md: each provider the node instantiated for its platform answers with
an overall verdict, the devices it found (even when unusable), and every
capability with one of four states — available, unavailable (with the reason
and operator action), not_checked (blocked by a prerequisite that failed),
not_applicable (wrong platform). The control plane stores what the node
reports and serves it to the panel verbatim; it never re-derives, scores, or
filters a provider's own reasons.
"""

import json
from enum import StrEnum

from pydantic import BaseModel, ConfigDict, Field

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.probe_evidence import ProbeEvidence


class ProviderDetectionModel(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)


class DetectionStatus(StrEnum):
    """One provider's overall detection verdict."""

    UNSPECIFIED = "unspecified"
    FULLY_CAPABLE = "fully_capable"
    PARTIALLY_CAPABLE = "partially_capable"
    HARDWARE_PRESENT_BUT_UNUSABLE = "hardware_present_but_unusable"
    NOT_PRESENT = "not_present"
    # The provider never applies on this platform, and the detection's
    # not_applicable_reason says why. Every known provider reports on every
    # machine, so the row set is identical everywhere.
    NOT_APPLICABLE = "not_applicable"


class CapabilityStatus(StrEnum):
    """One capability's state, the four-state vocabulary the panel renders."""

    AVAILABLE = "available"
    UNAVAILABLE = "unavailable"
    NOT_CHECKED = "not_checked"
    NOT_APPLICABLE = "not_applicable"


class HardwareUsability(StrEnum):
    """Whether one found device can be used."""

    USABLE = "usable"
    DRIVER_FAILED = "driver_failed"
    UNKNOWN = "unknown"
    # Found, but this release does not include support for its vendor.
    NOT_SUPPORTED = "not_supported"


class ProviderCapability(ProviderDetectionModel):
    """One capability of one provider; the reason is the node's own
    operator-facing text, carried whole."""

    name: str = Field(min_length=1, max_length=128)
    status: CapabilityStatus
    reason: str = ""


class DetectedHardware(ProviderDetectionModel):
    """One device the detection chain found, reported even when unusable."""

    device_identifier: str = Field(default="", max_length=255)
    vendor: str = Field(min_length=1, max_length=64)
    model_name: str = Field(default="", max_length=255)
    pci_identifier: str = Field(default="", max_length=32)
    # The GPU core count the platform stated for this device in its own
    # hardware report; 0 when the platform states none.
    gpu_core_count: int = Field(default=0, ge=0, le=1024)
    usability: HardwareUsability = HardwareUsability.UNKNOWN
    usability_detail: str = ""


class DependencyState(StrEnum):
    """A dependency gate's four-state verdict: every expected dependency
    carries a row whatever the verdict, because an absent row leaves the
    operator guessing and the absent row is often the diagnostic itself."""

    AVAILABLE = "available"
    NOT_CHECKED = "not_checked"
    UNAVAILABLE = "unavailable"
    NOT_APPLICABLE = "not_applicable"


class DependencyForm(StrEnum):
    """A finding's boundary: host things live on the machine (machine
    state, reboots, one version at a time), containerized things are
    packaged as images (atomic to swap, side by side, no drift). A
    property of what the node found, never of the name; unspecified when
    the gate could not run."""

    HOST = "host"
    CONTAINERIZED = "containerized"
    UNSPECIFIED = "unspecified"


class ProviderDependencyVersion(ProviderDetectionModel):
    """One dependency's row as the chain reported it — the debugging record:
    the panel and `onprem-ai-node doctor` render the same values the detection gates
    used. The version is the vendor's own spelling, never normalized, and
    rides only an available row; every other row carries its reason."""

    # "driver", "nvml-library", "cuda", "nvidia-container-toolkit" — one
    # stable name per dependency.
    name: str = Field(min_length=1, max_length=64)
    # Empty when the state is anything but available.
    version: str = Field(default="", max_length=64)
    state: DependencyState = DependencyState.AVAILABLE
    # The operator-facing reason when the state is anything but available.
    # UI strings never contain em dashes.
    reason: str = Field(default="", max_length=500)
    form: DependencyForm = DependencyForm.UNSPECIFIED


class ProviderDetection(ProviderDetectionModel):
    """One provider's full detection outcome."""

    provider_name: str = Field(min_length=1, max_length=64)
    overall: DetectionStatus
    # Why a provider that never applies on this platform carries no
    # hardware here; empty for every real verdict.
    not_applicable_reason: str = Field(default="", max_length=500)
    devices: tuple[DetectedHardware, ...] = ()
    capabilities: tuple[ProviderCapability, ...] = ()
    dependency_versions: tuple[ProviderDependencyVersion, ...] = ()
    probe_evidence: tuple[ProbeEvidence, ...] = ()


#: The provider whose detection reads the NVIDIA driver and CUDA versions.
NVIDIA_PROVIDER_NAME = "nvidia"
#: The dependency rows that carry them, in the node's canonical spelling: the kernel
#: driver ("595.71.05") and the CUDA version that driver supports ("13.2").
NVIDIA_DRIVER_DEPENDENCY_NAME = "driver"
NVIDIA_CUDA_DEPENDENCY_NAME = "cuda"


class NvidiaDriverVersions(ProviderDetectionModel):
    """The NVIDIA driver and CUDA versions one hello reports, each None when the node
    reported no available row for it."""

    nvidia_driver_version: str | None
    nvidia_cuda_version: str | None


def nvidia_driver_versions_of(detections: list[ProviderDetection]) -> NvidiaDriverVersions:
    """The NVIDIA driver and CUDA versions out of a hello's provider detections.

    Only an available row carries a version; a row the node could not read, and a node
    with no NVIDIA detection at all, leave the version None rather than a guess.
    """
    versions: dict[str, str] = {}
    for detection in detections:
        if detection.provider_name != NVIDIA_PROVIDER_NAME:
            continue
        for dependency in detection.dependency_versions:
            if dependency.state == DependencyState.AVAILABLE and dependency.version:
                versions.setdefault(dependency.name, dependency.version)
    return NvidiaDriverVersions(
        nvidia_driver_version=versions.get(NVIDIA_DRIVER_DEPENDENCY_NAME),
        nvidia_cuda_version=versions.get(NVIDIA_CUDA_DEPENDENCY_NAME),
    )


def _enum_from_protobuf(value: int, proto_enum, prefix: str, domain_enum, unspecified: str):
    """Map one protobuf enum value onto its domain member: by the proto name
    with the given prefix stripped (PROVIDER_DEPENDENCY_STATE_NOT_CHECKED →
    NOT_CHECKED), constructing the domain enum by MEMBER NAME — the name
    follows Python's convention (uppercase, underscores) exactly as the
    proto's does, so the mapping is structural and cannot drift the way a
    value-based mapping can (a value-based mapping once rejected the node's
    registration because the hand-typed value used a hyphen where the
    proto-derived name used an underscore). The zero value is the
    unspecified member, by name."""
    if not value:
        return domain_enum(unspecified)
    name = proto_enum.Name(value)
    return domain_enum[name[len(prefix) :]]


def node_provider_detections_from_protobuf(
    capabilities: pb.NodeCapabilities,
) -> list[ProviderDetection]:
    """Read the provider detections out of a NodeHello's capabilities.

    A hello that carries none reads as the empty list, the honest absence, never
    an error.
    """
    detections: list[ProviderDetection] = []
    for message in capabilities.provider_detections:
        devices = tuple(
            DetectedHardware(
                device_identifier=device.device_identifier,
                vendor=device.vendor,
                model_name=device.model_name,
                pci_identifier=device.pci_identifier,
                gpu_core_count=device.gpu_core_count,
                usability=_enum_from_protobuf(
                    device.usability,
                    pb.HardwareUsability,
                    "HARDWARE_USABILITY_",
                    HardwareUsability,
                    "unknown",
                ),
                usability_detail=device.usability_detail,
            )
            for device in message.devices
        )
        capabilities_reported = tuple(
            ProviderCapability(
                name=capability.name,
                status=_enum_from_protobuf(
                    capability.status,
                    pb.CapabilityStatus,
                    "CAPABILITY_",
                    CapabilityStatus,
                    "available",
                ),
                reason=capability.reason,
            )
            for capability in message.capabilities
        )
        overall = _enum_from_protobuf(
            message.overall,
            pb.DetectionStatus,
            "DETECTION_STATUS_",
            DetectionStatus,
            "unspecified",
        )
        dependency_versions = tuple(
            ProviderDependencyVersion(
                name=dependency.name,
                version=dependency.version,
                state=_enum_from_protobuf(
                    dependency.state,
                    pb.ProviderDependencyState,
                    "PROVIDER_DEPENDENCY_STATE_",
                    DependencyState,
                    "available",
                ),
                reason=dependency.reason,
                form=_enum_from_protobuf(
                    dependency.form,
                    pb.ProviderDependencyForm,
                    "PROVIDER_DEPENDENCY_FORM_",
                    DependencyForm,
                    "unspecified",
                ),
            )
            for dependency in message.dependency_versions
        )
        probe_evidence = tuple(
            ProbeEvidence(
                probe=evidence.probe,
                output=evidence.output,
                error=evidence.error,
            )
            for evidence in message.probe_evidence
        )
        detections.append(
            ProviderDetection(
                provider_name=message.provider_name,
                overall=overall,
                not_applicable_reason=message.not_applicable_reason,
                devices=devices,
                capabilities=capabilities_reported,
                dependency_versions=dependency_versions,
                probe_evidence=probe_evidence,
            )
        )
    return detections


def node_provider_detections_from_storage(value: list) -> list[ProviderDetection]:
    """Read the provider detections back from the row's stored JSON: JSON
    validation, the same round-trip shape the hardware inventory uses, so
    the stored strings coerce back into their enums and lists into tuples."""
    if value is None:
        return []
    return [ProviderDetection.model_validate_json(json.dumps(detection)) for detection in value]


def provider_detections_to_storage(detections: list[ProviderDetection]) -> list[dict]:
    """Render the provider detections into the row's stored JSON shape."""
    return json.loads(json.dumps([detection.model_dump(mode="json") for detection in detections]))
