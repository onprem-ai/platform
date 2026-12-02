"""A pyright stub for the generated protobuf bindings.

The real module's classes are generated dynamically by grpcio-tools, and
pyright cannot see them; this stub says every attribute on the module is
Any, which silences the false positives without losing attribute-access
checking on the project's own classes (where real bugs like a missing
user_id field live).
"""

from typing import Any

def __getattr__(name: str) -> Any: ...  # noqa: ARG001
