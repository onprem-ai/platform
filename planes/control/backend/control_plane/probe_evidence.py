"""One probe a detection ran, with what came back — the transparency record
every detection carries, always.

The shared shape for both detection kinds: the hardware provider detections
and the inference engine detections carry the same probe evidence records.
The node bounds and redacts the text before sending; the control plane
stores and serves it verbatim, never re-derives or filters it. This module
is the one home of the shape, the counterpart of the Go node's
internal/probeevidence package.
"""

from pydantic import BaseModel, ConfigDict, Field


class ProbeEvidenceModel(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)


class ProbeEvidence(ProbeEvidenceModel):
    """One probe's record: what the node ran, what came back, and the
    probe's own failure text when it failed."""

    # What the node ran: the command line for a command probe, or the read
    # described as one line for a kernel-list or device-node probe.
    probe: str = Field(min_length=1, max_length=1024)
    # What came back — for a command probe, its combined stdout and stderr —
    # redacted and bounded by the node. A failed probe still carries
    # whatever it printed.
    output: str = ""
    # The probe's own failure text (the exit error, the permission
    # refusal); empty when the probe succeeded.
    error: str = Field(default="", max_length=8192)
