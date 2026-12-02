"""Inspecting one container of a replica on an inference node, on request.

The node reads the container from its container runtime and measures the filesystems
under its mounts; this package carries the operator's request to it and translates its
answer.
"""

from control_plane.container_inspect.api import router
from control_plane.container_inspect.broker import ContainerInspectBroker

__all__ = ["ContainerInspectBroker", "router"]
