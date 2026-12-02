"""One-off jobs next to an inference service replica, on its inference node.

A job is one container that runs to its end on the replica's own network, under the
same node rules as the replica's containers. The node keeps its output lines and how it
ended; this package sends it the commands and translates its answers. What a job does
is its caller's business (the replica benchmark is one).
"""

from control_plane.replica_jobs.broker import (
    ReplicaJobBroker,
    ReplicaJobRefused,
    ReplicaJobRequestSender,
    ReplicaJobView,
)

__all__ = ["ReplicaJobBroker", "ReplicaJobRefused", "ReplicaJobRequestSender", "ReplicaJobView"]
