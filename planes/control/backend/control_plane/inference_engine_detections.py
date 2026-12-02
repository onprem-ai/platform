"""The inference node's inference-engine detections, as reported in NodeHello.

The engine-presence counterpart of the provider detections: one check per
inference engine the node can start as a host process — the engine's name,
whether it is installed (detected, with the version the engine itself
reports) or not (not_detected, with the reason and the next step), and the
unspecified verdict a check that never completed carries (a defect in the
node's software or a wedged engine install, never an absence). The control
plane stores what the node reports and serves it to the panel verbatim; it
never re-derives, scores, or filters an engine's own reasons.
"""

import json
from enum import StrEnum

from pydantic import BaseModel, ConfigDict, Field

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.probe_evidence import ProbeEvidence
from control_plane.protobuf_storage import validated_enum_name


class InferenceEngineDetectionModel(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)


class InferenceEngineDetectionStatus(StrEnum):
    """One engine's presence-check verdict."""

    UNSPECIFIED = "unspecified"
    DETECTED = "detected"
    NOT_DETECTED = "not_detected"


class InferenceEngineDetection(InferenceEngineDetectionModel):
    """One engine's presence-check outcome; the reason is the node's own
    operator-facing text, carried whole."""

    # The contract engine name, "INFERENCE_ENGINE_LLAMA_SERVER".
    engine_name: str = Field(min_length=1, max_length=128)
    status: InferenceEngineDetectionStatus
    # When detected: the engine's own version spelling, empty when the
    # engine reports none.
    version: str = Field(default="", max_length=64)
    reason: str = Field(default="", max_length=2048)
    # What the node ran to find this engine and what came back, always.
    probe_evidence: tuple[ProbeEvidence, ...] = ()


def _status_from_protobuf(value: int) -> InferenceEngineDetectionStatus:
    """Map the protobuf enum onto its domain spelling: by name, with the
    enum prefix stripped (INFERENCE_ENGINE_DETECTION_STATUS_DETECTED →
    detected); the zero value is the unspecified member."""
    if not value:
        return InferenceEngineDetectionStatus.UNSPECIFIED
    name = validated_enum_name(
        pb.InferenceEngineDetectionStatus, value, described_as="inference engine detection status"
    )
    return InferenceEngineDetectionStatus(
        name[len("INFERENCE_ENGINE_DETECTION_STATUS_") :].lower()
    )


def node_inference_engine_detections_from_protobuf(
    capabilities: pb.NodeCapabilities,
) -> list[InferenceEngineDetection]:
    """Read the engine detections out of a NodeHello's capabilities.

    A hello that carries none reads as the empty list, the honest absence, never
    an error.
    """
    detections: list[InferenceEngineDetection] = []
    for message in capabilities.inference_engine_detections:
        detections.append(
            InferenceEngineDetection(
                engine_name=message.engine_name,
                status=_status_from_protobuf(message.status),
                version=message.version,
                reason=message.reason,
                probe_evidence=tuple(
                    ProbeEvidence(
                        probe=evidence.probe,
                        output=evidence.output,
                        error=evidence.error,
                    )
                    for evidence in message.probe_evidence
                ),
            )
        )
    return detections


def node_inference_engine_detections_from_storage(
    value: list,
) -> list[InferenceEngineDetection]:
    """Read the engine detections back from the row's stored JSON: JSON
    validation, the same round-trip shape the provider detections use, so
    the stored strings coerce back into their enums."""
    if value is None:
        return []
    return [
        InferenceEngineDetection.model_validate_json(json.dumps(detection))
        for detection in value
    ]


def inference_engine_detections_to_storage(
    detections: list[InferenceEngineDetection],
) -> list[dict]:
    """Render the engine detections into the row's stored JSON shape."""
    return json.loads(
        json.dumps([detection.model_dump(mode="json") for detection in detections])
    )
