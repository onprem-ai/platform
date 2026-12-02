"""The one shape of an error on the control plane's HTTP and Socket.IO surfaces.

``ErrorDetail`` is one message on the wire (contract) and one row shape in storage
(``control_plane.protobuf_storage.error_detail_to_storage``); it is one view here too.
Two names for one shape is exactly what CLAUDE.md's naming rule forbids, and the model
weights surface used to carry a second one called ``ErrorDetailStatus``.
"""

from pydantic import BaseModel, ConfigDict


class ErrorDetailView(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    code: str
    message: str
    retryable: bool
    context: dict[str, str]
