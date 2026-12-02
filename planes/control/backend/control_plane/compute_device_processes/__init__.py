"""Asking an inference node who holds its GPUs, and stopping one, from the control plane.

The node owns the answer; this package only carries the question and its reply. Every
field that arrives is the node's observation, and nothing here re-derives ownership,
decides whether a process may be stopped, or improves on the reason the node gave. The
rules live on the node, in one implementation shared with its own CLI.
"""

from control_plane.compute_device_processes.api import router
from control_plane.compute_device_processes.broker import ComputeDeviceProcessBroker

__all__ = ["ComputeDeviceProcessBroker", "router"]
