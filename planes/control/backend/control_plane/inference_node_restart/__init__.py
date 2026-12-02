"""Restarting an inference node's software, from the control plane.

The node owns the restart, the same restart-by-exit its software update runs; this
package carries the operator's request to it and translates its answer.
"""

from control_plane.inference_node_restart.api import router
from control_plane.inference_node_restart.broker import InferenceNodeRestartBroker

__all__ = ["InferenceNodeRestartBroker", "router"]
